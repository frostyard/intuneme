package nspawn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/frostyard/intuneme/internal/nshelper"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/frostyard/intuneme/internal/sudo"
)

// StandardPATH is the standard executable search path expected by Ubuntu.
const StandardPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// validDisplay matches X11 display formats: ":N" or ":N.S" or "host:N" or "host:N.S"
var validDisplay = regexp.MustCompile(`^[a-zA-Z0-9._-]*:[0-9]+(\.[0-9]+)?$`)

// BindMount represents a host:container bind mount pair.
type BindMount struct {
	Host      string
	Container string
	ReadOnly  bool
}

// ProductNamePath is the DMI product name file read by the container's Intune portal.
const ProductNamePath = "/sys/class/dmi/id/product_name"

var hostProductNamePath = ProductNamePath

// OverrideHostProductNamePath is a test hook that replaces the host DMI probe.
// Tests must call restore and must not use this hook concurrently.
func OverrideHostProductNamePath(path string) (restore func()) {
	old := hostProductNamePath
	hostProductNamePath = path
	return func() { hostProductNamePath = old }
}

// CheckHostProductName reports whether the host exposes the DMI product name
// file. systemd-nspawn cannot create a missing bind target in the read-only
// sysfs, so a product_name override needs it to exist before boot.
func CheckHostProductName() error {
	if _, err := os.Stat(hostProductNamePath); err != nil {
		return fmt.Errorf("host DMI product name is unavailable; remove product_name from config.toml: %w", err)
	}
	return nil
}

// WriteProductNameFile atomically prepares the file for a read-only DMI bind.
// The private directory protects the source; the file is readable by container users.
func WriteProductNameFile(stateDir, name string) (string, error) {
	file := filepath.Join(stateDir, "dmi", "product_name")
	// systemd-nspawn splits a bind spec at ':' and reads '\\' as an escape, so
	// either character would make it read a different source path.
	if strings.ContainsAny(file, ":\\") || !filepath.IsAbs(file) {
		return "", fmt.Errorf("product name file path %q must be absolute and must not contain ':' or '\\'", file)
	}
	if err := CheckHostProductName(); err != nil {
		return "", err
	}
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create product name directory: %w", err)
	}
	// MkdirAll and Chmod follow a symlink; refuse one so the file stays in the state root.
	if info, err := os.Lstat(dir); err != nil {
		return "", fmt.Errorf("check product name directory: %w", err)
	} else if !info.IsDir() {
		return "", fmt.Errorf("product name directory %q is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("set product name directory mode: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".product_name-*")
	if err != nil {
		return "", fmt.Errorf("create product name temp file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(name + "\n"); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write product name: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close product name file: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return "", fmt.Errorf("set product name file mode: %w", err)
	}
	if err := os.Rename(tmp.Name(), file); err != nil {
		return "", fmt.Errorf("replace product name file: %w", err)
	}
	return file, nil
}

// ProductNameMount presents file as the container's read-only DMI product name.
func ProductNameMount(file string) BindMount {
	return BindMount{Host: file, Container: ProductNamePath, ReadOnly: true}
}

// xauthorityPatterns are searched in XDG_RUNTIME_DIR when $XAUTHORITY is unset.
var xauthorityPatterns = []string{
	".mutter-Xwaylandauth.*",
	"xauth_*",
}

// findXAuthority locates the host's Xauthority file.
func findXAuthority(uid int) string {
	// Check env first
	if xa := os.Getenv("XAUTHORITY"); xa != "" {
		if _, err := os.Stat(xa); err == nil {
			return xa
		}
	}
	// Glob for known patterns in runtime dir
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	for _, pattern := range xauthorityPatterns {
		matches, _ := filepath.Glob(filepath.Join(runtimeDir, pattern))
		if len(matches) > 0 {
			return matches[0]
		}
	}
	// Check classic location
	if home, err := os.UserHomeDir(); err == nil {
		xa := filepath.Join(home, ".Xauthority")
		if _, err := os.Stat(xa); err == nil {
			return xa
		}
	}
	return ""
}

// displayMarkerPath is the container-side path where the host DISPLAY value is stored.
// Written by the CLI before boot; read by the launch prologue, session setup,
// and the broker service.
const displayMarkerPath = "etc/intuneme-host-display"

const hostX11SocketDir = "/tmp/.X11-unix"

// HostDisplay returns the explicit X11 DISPLAY or "" if it is absent or
// unusable. It never selects another display.
func HostDisplay() string {
	return hostDisplay(os.Getenv("DISPLAY"), hostX11SocketDir)
}

func hostDisplay(display, socketDir string) string {
	if !validDisplay.MatchString(display) {
		return ""
	}

	// Require the named socket for local displays (":N" or ":N.S").
	// A display with a host name uses no local socket.
	if num, ok := strings.CutPrefix(display, ":"); ok {
		num, _, _ = strings.Cut(num, ".")
		if !isSocket(filepath.Join(socketDir, "X"+num)) {
			return ""
		}
	}

	return display
}

func isSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// WriteDisplayMarker writes the host DISPLAY value into the container rootfs
// so that container scripts and services can read it. An empty value clears
// the previous boot's display without guessing a replacement.
// Uses sudo install because the rootfs /etc/ is owned by root.
func WriteDisplayMarker(r runner.Runner, rootfs, display string) error {
	if display != "" && !validDisplay.MatchString(display) {
		return fmt.Errorf("invalid display value: %q", display)
	}

	content := fmt.Sprintf("DISPLAY=%s\n", display)
	path := filepath.Join(rootfs, displayMarkerPath)
	return sudo.WriteFile(r, path, []byte(content), 0644)
}

// defaultWaylandSocket is the socket name assumed when $WAYLAND_DISPLAY is
// unset. It is Mutter's name, and the one a bare X11 session will not have.
const defaultWaylandSocket = "wayland-0"

// HostWaylandSocket returns the host path of the session's Wayland socket.
//
// The name is not fixed. Compositors number their socket by the first free
// slot, so Mutter typically lands on wayland-0 while Sway and Hyprland
// commonly use wayland-1. Assuming wayland-0 means the bind is silently
// skipped on those sessions and /run/host-wayland never appears in the
// container. The launch prologue leaves WAYLAND_DISPLAY unset, so the Edge
// wrapper keeps DISPLAY for X11 instead of forcing Wayland.
//
// $WAYLAND_DISPLAY is the authoritative answer. Per the Wayland protocol it
// holds either a socket name relative to $XDG_RUNTIME_DIR or an absolute
// path; both are accepted here.
func HostWaylandSocket(runtimeDir string) string {
	display := os.Getenv("WAYLAND_DISPLAY")
	if display == "" {
		return filepath.Join(runtimeDir, defaultWaylandSocket)
	}
	if filepath.IsAbs(display) {
		return display
	}
	return filepath.Join(runtimeDir, display)
}

// ContainerWaylandSocket is the destination of the host compositor socket.
const ContainerWaylandSocket = "/run/host-wayland"

func displayMounts(x11Dir, wayland string) []BindMount {
	var mounts []BindMount
	if info, err := os.Stat(x11Dir); err == nil && info.IsDir() {
		mounts = append(mounts, BindMount{Host: x11Dir, Container: hostX11SocketDir})
	}
	if isSocket(wayland) {
		mounts = append(mounts, BindMount{Host: wayland, Container: ContainerWaylandSocket})
	}
	return mounts
}

// DetectHostSockets checks which optional host sockets/files exist and returns
// bind mount pairs for them.
func DetectHostSockets(uid int) []BindMount {
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	checks := []struct {
		hostPath      string
		containerPath string
	}{
		{runtimeDir + "/pipewire-0", "/run/host-pipewire"},
		{runtimeDir + "/pulse/native", "/run/host-pulse"},
	}

	mounts := displayMounts(hostX11SocketDir, HostWaylandSocket(runtimeDir))
	for _, c := range checks {
		if _, err := os.Stat(c.hostPath); err == nil {
			mounts = append(mounts, BindMount{Host: c.hostPath, Container: c.containerPath})
		}
	}

	// Xauthority: required for X11 display access
	if xa := findXAuthority(uid); xa != "" {
		mounts = append(mounts, BindMount{Host: xa, Container: "/run/host-xauthority"})
	}

	return mounts
}

// DetectDRIDevices scans for DRM card and render devices. Returns individual
// device bind mounts instead of a directory bind so nspawn can grant each node
// in the cgroup DeviceAllow list.
func DetectDRIDevices() []BindMount {
	var mounts []BindMount
	for _, pattern := range []string{"/dev/dri/card*", "/dev/dri/renderD*"} {
		matches, _ := filepath.Glob(pattern)
		for _, dev := range matches {
			mounts = append(mounts, BindMount{Host: dev, Container: dev})
		}
	}
	return mounts
}

// DetectBlockDevices scans for all block devices and resolves
// their block device paths. Intune reads these directly to verify encryption
// and requires the full block topology to be present in the container.
func DetectBlockDevices() []BindMount {
	out, err := exec.Command("lsblk", "-o", "NAME,FSTYPE", "-p", "-r").Output()
	if err != nil {
		return nil
	}
	var mounts []BindMount
	lines := strings.Split(string(out), "\n")
	for _, line := range lines {
		parts := strings.Split(line, " ")
		if len(parts) >= 1 && strings.HasPrefix(parts[0], "/dev/") {
			devPath := parts[0]
			if target, err := filepath.EvalSymlinks(devPath); err == nil {
				mounts = append(mounts, BindMount{Host: target, Container: target})
			} else {
				mounts = append(mounts, BindMount{Host: devPath, Container: devPath})
			}
		}
	}
	return mounts
}

// BuildBootArgs returns the systemd-nspawn arguments to boot the container.
// DRI devices are detected internally; nvidiaDevices are detected by the caller
// because Nvidia also needs host library and ICD setup.
func BuildBootArgs(rootfs, machine, intuneHome, containerHome string, sockets []BindMount, nvidiaDevices []BindMount) []string {
	return buildBootArgs(rootfs, machine, intuneHome, containerHome, sockets, DetectDRIDevices(), DetectBlockDevices(), nvidiaDevices)
}

func buildBootArgs(rootfs, machine, intuneHome, containerHome string, sockets, driDevices, blockDevices, nvidiaDevices []BindMount) []string {
	args := []string{
		"-D", rootfs,
		fmt.Sprintf("--machine=%s", machine),
		fmt.Sprintf("--bind=%s:%s", intuneHome, containerHome),
		"--setenv=PATH=" + StandardPATH,
	}
	// Bind EFI into the container so that Secure Boot status can be interrogated.
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		args = append(args, "--bind-ro=/sys/firmware/efi")
	}
	// Bind DRI devices individually and grant rwm in the cgroup. systemd-nspawn's
	// automatic device policy grants only rw for these nodes, but WebKitGTK's
	// auth browser needs DRM ioctls that create GBM/KMS buffers.
	for _, dri := range driDevices {
		args = append(args, fmt.Sprintf("--bind=%s", dri.Host))
		args = append(args, fmt.Sprintf("--property=DeviceAllow=%s rwm", dri.Host))
	}
	// Bind all used block devices into the container so Intune can see the full topology.
	for _, blk := range blockDevices {
		args = append(args, fmt.Sprintf("--bind-ro=%s", blk.Host))
		args = append(args, fmt.Sprintf("--property=DeviceAllow=%s r", blk.Host))
	}
	// Bind the LVM mappers into the container so Intune can investigate provenance
	if _, err := os.Stat("/dev/mapper"); err == nil {
		args = append(args, "--bind-ro=/dev/mapper")
		args = append(args, "--property=DeviceAllow=/dev/mapper/control r")
	}
	// Bind Nvidia device nodes with explicit cgroup DeviceAllow.
	for _, dev := range nvidiaDevices {
		args = append(args, fmt.Sprintf("--bind=%s", dev.Host))
		args = append(args, fmt.Sprintf("--property=DeviceAllow=%s rwm", dev.Host))
	}
	for _, s := range sockets {
		if s.ReadOnly {
			args = append(args, fmt.Sprintf("--bind-ro=%s:%s", s.Host, s.Container))
		} else {
			args = append(args, fmt.Sprintf("--bind=%s:%s", s.Host, s.Container))
		}
	}
	args = append(args, "-q", "--console=pipe", "-b")
	return args
}

// BuildShellArgs returns the machinectl shell arguments for an interactive session.
// Uses a login shell so /etc/profile.d scripts run (sets XAUTHORITY, audio, etc).
func BuildShellArgs(machine, user string) []string {
	return []string{"shell", fmt.Sprintf("%s@%s", user, machine), "/bin/bash", "--login"}
}

func machinectlValue(r runner.Runner, machine, property string) (string, error) {
	out, err := r.Run("machinectl", "show", machine, "-p", property, "--value")
	if err != nil {
		return "", fmt.Errorf("machinectl show failed: %w", err)
	}

	value := strings.TrimSpace(string(out))
	if value == "" || value == "0" {
		return "", fmt.Errorf("container %s property %s is unavailable", machine, property)
	}
	return value, nil
}

// LeaderPID returns the PID of the container's init process (Leader) as reported
// by machinectl, which is used to enter the container's namespaces via nsenter.
func LeaderPID(r runner.Runner, machine string) (string, error) {
	return machinectlValue(r, machine, "Leader")
}

// MachineUnit returns the systemd unit currently backing the machine.
func MachineUnit(r runner.Runner, machine string) (string, error) {
	return machinectlValue(r, machine, "Unit")
}

const (
	complianceSetupTimeout = 45 * time.Second // includes the up-to-30s user-bus wait
	complianceKillGrace    = 2 * time.Second
	complianceCallTimeout  = complianceSetupTimeout + complianceKillGrace + 3*time.Second
)

// PrepareComplianceSession runs only session setup, without a login or an app.
// The existing helper drops to the configured UID before running the script.
// Session setup checks for a graphical session before it opens the timer gate.
func PrepareComplianceSession(r runner.ContextRunner, uid int) error {
	// Time out inside the container, as the user who owns the session setup
	// process. The host deadline also bounds the helper call and output wait.
	// sudo -n prevents an authentication prompt if setup cannot use the rule.
	script := complianceSetupScript(uid, complianceSetupTimeout, complianceKillGrace)
	ctx, cancel := context.WithTimeout(context.Background(), complianceCallTimeout)
	defer cancel()
	out, err := r.RunContext(ctx, "sudo", append([]string{"-n"}, buildNsenterArgs(script)...)...)
	if err != nil {
		var exit *exec.ExitError
		if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) ||
			(errors.As(err, &exit) && (exit.ExitCode() == 124 || exit.ExitCode() == 137)) {
			return fmt.Errorf("session setup timed out: %w", err)
		}
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("session setup failed: %w: %s", err, msg)
		}
		return fmt.Errorf("session setup failed: %w", err)
	}
	return nil
}

func complianceSetupScript(uid int, deadline, grace time.Duration) string {
	setup := sessionBusEnvScript(uid) + `
exec /usr/local/bin/intuneme-session-setup --check-in`
	// GNU timeout accepts fractional seconds, not Go's duration syntax.
	return fmt.Sprintf("exec /usr/bin/timeout -k %gs %gs /bin/bash -c %s", grace.Seconds(), deadline.Seconds(), ShellQuote(setup))
}

// Exec runs a command non-interactively inside the container as the given user.
// It invokes the privileged helper, which resolves and validates the container
// leader itself and drops to the configured UID before exec. Requires
// passwordless sudo for the helper (installed by intuneme init/start via
// /etc/sudoers.d/intuneme-exec).
//
// When the prologue gave up waiting for the user session bus, the returned
// error matches ErrSessionBusTimeout (errors.Is). Its text is the same either
// way.
func Exec(r runner.Runner, uid int, command string) error {
	script := buildSessionEnvScript(uid) +
		fmt.Sprintf("\nnohup %s >/dev/null 2>&1 &", command)
	if out, err := r.Run("sudo", buildNsenterArgs(script)...); err != nil {
		// The prologue's stderr reaches the runner as output: it carries the
		// reason the launch failed, such as a session bus that never appeared.
		msg := strings.TrimSpace(string(out))
		e := &execError{busTimeout: isSessionBusTimeout(out, uid)}
		if msg != "" {
			e.err = fmt.Errorf("exec in container failed: %w: %s", err, msg)
		} else {
			e.err = fmt.Errorf("exec in container failed: %w", err)
		}
		return e
	}
	return nil
}

// ErrSessionBusTimeout matches (errors.Is) an Exec error whose launch failed
// because the container user session bus did not appear in time.
var ErrSessionBusTimeout = errors.New("container user session bus timeout")

// execError is an Exec failure. It adds no text to the wrapped error; it only
// marks a session bus timeout for errors.Is.
type execError struct {
	err        error
	busTimeout bool
}

func (e *execError) Error() string { return e.err.Error() }
func (e *execError) Unwrap() error { return e.err }
func (e *execError) Is(target error) bool {
	return e.busTimeout && target == ErrSessionBusTimeout
}

// isSessionBusTimeout reports whether 1 line of out, trimmed, is exactly the
// diagnostic that userBusWaitScript writes for uid. A substring match is not
// enough: sudo quotes the submitted script (which holds the echo line) in a
// policy-denial message.
func isSessionBusTimeout(out []byte, uid int) bool {
	re := regexp.MustCompile("^" + regexp.QuoteMeta(fmt.Sprintf("%s (/run/user/%d%s", sessionBusTimeoutPrefix, uid, sessionBusTimeoutMiddle)) +
		"[0-9]+" + regexp.QuoteMeta(sessionBusTimeoutTail) + "$")
	for _, line := range strings.Split(string(out), "\n") {
		if re.MatchString(strings.TrimSpace(line)) {
			return true
		}
	}
	return false
}

// ExecForeground runs a command inside the container in the FOREGROUND with the
// caller's stdin/stdout/stderr attached. Unlike Exec it does not background the
// process; this is required for stdio-transport servers (e.g. MCP) where the
// parent must speak JSON-RPC over the child's stdin/stdout. No TTY is allocated
// (the helper does not allocate a TTY), which keeps the JSON-RPC framing
// intact. Reuses the same helper as Exec, so the intuneme-exec sudoers rule
// authorizes it passwordless.
func ExecForeground(r runner.Runner, uid int, command string) error {
	script := buildSessionEnvScript(uid) + fmt.Sprintf("\nexec %s", command)
	if err := r.RunAttached("sudo", buildNsenterArgs(script)...); err != nil {
		return fmt.Errorf("foreground exec in container failed: %w", err)
	}
	return nil
}

// MCPMountDir is the fixed container path where the host directory holding an
// MCP server binary is bind-mounted by EnsureBind. The mount is runtime-only
// (gone on poweroff) so the binary never enters the rootfs and survives
// `intuneme recreate`.
const MCPMountDir = nshelper.MCPMountDir

// EnsureBind makes hostDir available read-only at MCPMountDir inside the running
// machine, idempotently. It first probes whether probePath already exists inside
// the container (via the privileged helper) and only calls
// the scoped machine helper if it does not. The helper forces a read-only bind
// of a user-owned directory at the fixed MCP mount path, so it re-establishes
// the mount after a recreate without exposing broad machinectl management.
func EnsureBind(r runner.Runner, hostDir, probePath string) error {
	probe := buildNsenterArgs("test -e " + ShellQuote(probePath))
	if _, err := r.Run("sudo", probe...); err == nil {
		return nil // already bound and visible
	}
	if out, err := r.Run("sudo", nshelper.MachineHelperPath, "bind", hostDir); err != nil {
		return fmt.Errorf("bind %s into container: %w\n%s", hostDir, err, out)
	}
	return nil
}

// sessionBusWaitAttempts bounds how long a launch waits for the container user's
// session bus: 150 attempts of 0.2s is 30 seconds, which matches the linger
// retry window in cmd/start.go, so a launch that races `intuneme start`
// outlasts linger setup instead of failing on it.
const sessionBusWaitAttempts = 150

// The diagnostic line that userBusWaitScript writes to stderr when the session
// bus does not appear is
//
//	<prefix> (<$XDG_RUNTIME_DIR><middle><seconds><tail>
//
// Exec matches the whole line (isSessionBusTimeout) to mark the error as
// ErrSessionBusTimeout; both use these constants so they cannot drift.
const (
	sessionBusTimeoutPrefix = "intuneme: the container user session bus"
	sessionBusTimeoutMiddle = "/bus) is not ready after "
	sessionBusTimeoutTail   = " s; run 'intuneme start' and try again"
)

// userBusWaitScript returns a shell snippet that waits, bounded, for the
// container user's session bus at $XDG_RUNTIME_DIR/bus: attempts tries, 0.2s
// apart. The GNOME extension can launch an app while `intuneme start` is still
// enabling linger, or while user@<uid> is still starting after boot.
//
// When the bus does not appear the snippet writes 1 line to stderr and exits
// non-zero, so the app or MCP server is never started without a session bus: the
// identity broker then cannot authenticate and the keyring stays locked, which
// is worse than a launch that fails and says why. Nothing here writes to
// stdout, because a foreground stdio server uses stdout for JSON-RPC.
func userBusWaitScript(attempts int) string {
	return fmt.Sprintf(
		`# Wait for the container user's session bus: session setup below needs it for
# the D-Bus activation environment and the keyring unlock.
_bus_wait=0
while [ ! -S "$XDG_RUNTIME_DIR/bus" ] && [ "$_bus_wait" -lt %d ]; do
    sleep 0.2
    _bus_wait=$((_bus_wait + 1))
done
if [ ! -S "$XDG_RUNTIME_DIR/bus" ]; then
    echo "`+sessionBusTimeoutPrefix+` ($XDG_RUNTIME_DIR`+sessionBusTimeoutMiddle+`%d`+sessionBusTimeoutTail+`" >&2
    exit 1
fi`, attempts, attempts/5)
}

// sessionBusEnvScript configures the local container user bus and waits for it.
func sessionBusEnvScript(uid int) string {
	return fmt.Sprintf(`export PATH=%s
export XDG_RUNTIME_DIR=/run/user/%d
export DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus
%s`, StandardPATH, uid, uid, userBusWaitScript(sessionBusWaitAttempts))
}

// buildSessionEnvScript returns the shell prologue that initializes a container
// session the same way an interactive login would: display/audio/D-Bus/keyring.
// Shared by Exec (background GUI apps) and ExecForeground (stdio servers).
// Session prologue output is redirected to stderr so it never pollutes stdout:
// for foreground stdio servers stdout must carry only JSON-RPC.
func buildSessionEnvScript(uid int) string {
	return sessionBusEnvScript(uid) + `
# Use the display recorded by start, not the environment of the caller.
# The session setup child reads the same marker for the D-Bus broker.
DISPLAY=
if [ -f /` + displayMarkerPath + ` ]; then
    . /` + displayMarkerPath + `
fi
export DISPLAY
export XAUTHORITY=/run/host-xauthority
export PIPEWIRE_REMOTE=/run/host-pipewire
export PULSE_SERVER=unix:/run/host-pulse
# Export Wayland only with a mounted socket: the Edge wrapper drops DISPLAY
# when WAYLAND_DISPLAY is set. Screen sharing also needs the session type.
if [ -S /run/host-wayland ]; then
    export WAYLAND_DISPLAY=/run/host-wayland
    export XDG_SESSION_TYPE=wayland
fi
if [ -d /run/host-nvidia ]; then
    export __NV_PRIME_RENDER_OFFLOAD=1
    export __GLX_VENDOR_LIBRARY_NAME=nvidia
fi
# Initialize the session the same way an interactive login would. This is a
# non-login shell, so /etc/profile.d is never sourced; without this the D-Bus
# activation environment lacks DISPLAY/XAUTHORITY and the GTK identity broker
# crashes on activation (Edge can't authenticate), and the keyring stays locked.
if [ -x /usr/local/bin/intuneme-session-setup ]; then
    /usr/local/bin/intuneme-session-setup >&2
fi`
}

// NsenterHelperDir is the root-owned directory holding the privileged helper.
const NsenterHelperDir = nshelper.Dir

// NsenterHelperPath is the fixed helper authorized by the intuneme-exec
// sudoers rule. The helper resolves the container leader itself; the caller
// supplies only the script to run as the container user.
const NsenterHelperPath = nshelper.Path

// buildNsenterArgs returns the argument vector (sans the leading "sudo") that
// invokes the privileged helper. The shape matches the intuneme-exec sudoers
// rule exactly.
func buildNsenterArgs(script string) []string {
	return []string{NsenterHelperPath, "exec", script}
}

// ShellQuote single-quotes s for safe interpolation into a /bin/sh command.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Boot starts the nspawn container in the background using sudo.
func Boot(r runner.Runner, rootfs, machine, intuneHome, containerHome string, sockets, nvidiaDevices []BindMount) error {
	args := append([]string{"systemd-nspawn"}, BuildBootArgs(rootfs, machine, intuneHome, containerHome, sockets, nvidiaDevices)...)
	return r.RunBackground("sudo", args...)
}

// ValidateSudo prompts for the sudo password if needed.
func ValidateSudo(r runner.Runner) error {
	return r.RunAttached("sudo", "-v")
}

// IsRunning checks if the machine is registered with machinectl.
func IsRunning(r runner.Runner, machine string) bool {
	_, err := r.Run("machinectl", "show", machine)
	return err == nil
}

// Shell opens an interactive session in the container via machinectl shell.
func Shell(r runner.Runner, machine, user string) error {
	args := BuildShellArgs(machine, user)
	return r.RunAttached("machinectl", args...)
}

// Stop powers off the container.
var machineHelperExists = func() bool { _, err := os.Stat(nshelper.MachineHelperPath); return err == nil }

func Stop(r runner.Runner, machine string) error {
	// Missing helper on upgrade: authenticate normally, never restore the old
	// broad polkit grant. Existing helper failures do not trigger a fallback.
	if !machineHelperExists() {
		if err := ValidateSudo(r); err != nil {
			return err
		}
		if out, err := r.Run("sudo", "machinectl", "poweroff", machine); err != nil {
			return fmt.Errorf("authenticated poweroff: %w: %s", err, out)
		}
		return nil
	}
	out, err := r.Run("sudo", nshelper.MachineHelperPath, "stop")
	if err != nil {
		return fmt.Errorf("container stop failed: %w\n%s", err, out)
	}
	return nil
}

// DefaultStopPoll and DefaultStopAttempts bound the wait for a machine to
// deregister from systemd-machined (30s total).
const (
	DefaultStopPoll     = 500 * time.Millisecond
	DefaultStopAttempts = 60
)

// StopAndWait powers off the container and blocks until systemd-machined has
// deregistered it, or the poll budget is exhausted.
//
// Every caller that touches the rootfs afterwards MUST use this rather than
// Stop: `machinectl poweroff` only signals the container's init and returns
// immediately, so systemd-nspawn is still tearing down the rootfs (and its
// /sys, /proc and cgroup mounts) when Stop returns. Deleting the rootfs in
// that window fails partway through with "Directory not empty", leaving a
// half-erased tree behind.
func StopAndWait(r runner.Runner, machine string, pollInterval time.Duration, maxAttempts int) error {
	if err := Stop(r, machine); err != nil {
		return err
	}
	for range maxAttempts {
		if !IsRunning(r, machine) {
			return nil
		}
		time.Sleep(pollInterval)
	}
	return fmt.Errorf("container %s did not stop within %s", machine, pollInterval*time.Duration(maxAttempts))
}
