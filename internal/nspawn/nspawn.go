package nspawn

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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

// DetectHostUdevDataBind returns a read-only bind mount for the host's udev
// database when it exists. The database supplies filesystem metadata for
// Himmelblau's compliance checks without exposing the host directory writable.
func DetectHostUdevDataBind() (BindMount, bool, error) {
	return detectUdevDataBind("/run/udev/data")
}

func detectUdevDataBind(path string) (BindMount, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return BindMount{}, false, nil
	}
	if err != nil {
		return BindMount{}, false, fmt.Errorf("stat udev data directory %s: %w", path, err)
	}
	if !info.IsDir() {
		return BindMount{}, false, fmt.Errorf("udev data path %s is not a directory", path)
	}
	return BindMount{Host: path, Container: path, ReadOnly: true}, true, nil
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
// Written by the CLI before boot; read by intuneme-profile.sh and the broker service.
const displayMarkerPath = "etc/intuneme-host-display"

// HostDisplay returns the host's DISPLAY value, falling back to ":0".
// It validates that the corresponding X11 socket exists.
func HostDisplay() string {
	return hostDisplay(os.Getenv("DISPLAY"), "/tmp/.X11-unix")
}

// hostDisplay resolves display against socketDir and falls back to ":0" when
// display is empty, or when a local display (":N" or ":N.S") has no XN socket
// there. A display with a host part ("host:N") is returned as is. It exists so
// tests can use a t.TempDir: a socket on the test host's own display (such as
// X99 when the test runner itself runs on :99) cannot mask the fallback.
func hostDisplay(display, socketDir string) string {
	if display == "" {
		return ":0"
	}

	// Validate the X11 socket exists (display ":N" -> <socketDir>/XN)
	if num, ok := strings.CutPrefix(display, ":"); ok {
		// Strip screen number if present (e.g., ":1.0" -> "1")
		if idx := strings.IndexByte(num, '.'); idx >= 0 {
			num = num[:idx]
		}
		socket := filepath.Join(socketDir, "X"+num)
		if _, err := os.Stat(socket); err != nil {
			return ":0"
		}
	}

	return display
}

// WriteDisplayMarker writes the host DISPLAY value into the container rootfs
// so that container scripts and services can read it.
// Uses sudo install because the rootfs /etc/ is owned by root.
func WriteDisplayMarker(r runner.Runner, rootfs, display string) error {
	if !validDisplay.MatchString(display) {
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
// skipped on those sessions, /run/host-wayland never appears in the
// container, and the session script leaves WAYLAND_DISPLAY unset — so Edge
// fails to connect to any compositor and GTK apps fall back to X11.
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

// DetectHostSockets checks which optional host sockets/files exist and returns
// bind mount pairs for them.
func DetectHostSockets(uid int) []BindMount {
	runtimeDir := fmt.Sprintf("/run/user/%d", uid)
	checks := []struct {
		hostPath      string
		containerPath string
	}{
		{HostWaylandSocket(runtimeDir), "/run/host-wayland"},
		{runtimeDir + "/pipewire-0", "/run/host-pipewire"},
		{runtimeDir + "/pulse/native", "/run/host-pulse"},
	}

	var mounts []BindMount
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
		"--bind=/tmp/.X11-unix",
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

// CheckRuntimeBind verifies a boot-time mount without granting runtime bind access.
func CheckRuntimeBind(r runner.Runner, markerPath string) error {
	if out, err := r.Run("sudo", buildNsenterArgs("test -f "+ShellQuote(markerPath))...); err != nil {
		return fmt.Errorf("container runtime bind %s is unavailable; stop and start the container with this CLI before enrolling: %w\n%s", markerPath, err, out)
	}
	return nil
}

// sessionBusWaitAttempts sets the user-bus wait budget in 0.2-second units:
// 150 units is 30 seconds, which matches the linger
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

// userBusWaitScript waits for a responsive container user bus, probing 0.2s
// apart with a total timeout of attempts * 0.2s. A persistent runtime directory
// can hold a stale socket from the previous boot.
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
if ! timeout %.1fs /bin/bash -c '
    until [ -S "$XDG_RUNTIME_DIR/bus" ] &&
        busctl --address="unix:path=$XDG_RUNTIME_DIR/bus" --timeout=1s \
            call org.freedesktop.DBus /org/freedesktop/DBus org.freedesktop.DBus GetId >/dev/null 2>&1; do
        sleep 0.2
    done
'; then
    echo "`+sessionBusTimeoutPrefix+` ($XDG_RUNTIME_DIR`+sessionBusTimeoutMiddle+`%d`+sessionBusTimeoutTail+`" >&2
    exit 1
fi`, float64(attempts)/5, attempts/5)
}

// buildSessionEnvScript returns the shell prologue that initializes a container
// session the same way an interactive login would: display/audio/D-Bus/keyring.
// Shared by Exec (background GUI apps) and ExecForeground (stdio servers).
// Session prologue output is redirected to stderr so it never pollutes stdout:
// for foreground stdio servers stdout must carry only JSON-RPC.
func buildSessionEnvScript(uid int) string {
	uidStr := fmt.Sprintf("%d", uid)
	display := HostDisplay()
	return fmt.Sprintf(
		`export PATH=%s
export DISPLAY=%s
export XAUTHORITY=/run/host-xauthority
export WAYLAND_DISPLAY=/run/host-wayland
export PIPEWIRE_REMOTE=/run/host-pipewire
export PULSE_SERVER=unix:/run/host-pulse
export XDG_RUNTIME_DIR=/run/user/%s
export DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%s/bus
# WebRTC (Edge screen sharing) uses the ScreenCast portal only when
# XDG_SESSION_TYPE is "wayland". intuneme-session-setup below runs as a child
# process, so its exports do not reach the app: set it here.
if [ -S /run/host-wayland ]; then
    export XDG_SESSION_TYPE=wayland
fi
if [ -d /run/host-nvidia ]; then
    export __NV_PRIME_RENDER_OFFLOAD=1
    export __GLX_VENDOR_LIBRARY_NAME=nvidia
fi
%s
# Initialize the session the same way an interactive login would. This is a
# non-login shell, so /etc/profile.d is never sourced; without this the D-Bus
# activation environment lacks DISPLAY/XAUTHORITY and the GTK identity broker
# crashes on activation (Edge can't authenticate), and the keyring stays locked.
if [ -x /usr/local/bin/intuneme-session-setup ]; then
    /usr/local/bin/intuneme-session-setup >&2
fi`,
		StandardPATH, display, uidStr, uidStr, userBusWaitScript(sessionBusWaitAttempts),
	)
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

// SessionBusReady reports whether the container user's session bus socket exists.
func SessionBusReady(r runner.Runner, uid int) bool {
	_, err := r.Run("sudo", buildNsenterArgs(
		"test -S "+ShellQuote(fmt.Sprintf("/run/user/%d/bus", uid)))...)
	return err == nil
}

// Shell opens an interactive session in the container via machinectl shell.
func Shell(r runner.Runner, machine, user string) error {
	args := BuildShellArgs(machine, user)
	return r.RunAttached("machinectl", args...)
}

// HimmelblauPAMAuthenticate invokes the fail-closed PAM auth stack directly.
// It uses the foreground nsenter path because machinectl shell masks remote
// command exit status, including authentication cancellation.
func HimmelblauPAMAuthenticate(r runner.Runner, user, systemBusAddress string) error {
	script := fmt.Sprintf("exec /usr/bin/pamtester machine-shell %s authenticate", ShellQuote(user))
	if systemBusAddress != "" {
		script = fmt.Sprintf("export DBUS_SYSTEM_BUS_ADDRESS=%s; %s", ShellQuote(systemBusAddress), script)
	}
	if err := r.RunAttached("sudo", buildNsenterArgs(script)...); err != nil {
		return fmt.Errorf("himmelblau PAM authentication failed: %w", err)
	}
	return nil
}

// UserUID resolves a container account's UID through NSS, including
// Himmelblau's local-account-to-UPN mapping, from the running mount namespace.
func UserUID(r runner.Runner, user string) (int, error) {
	out, err := r.Run("sudo", buildNsenterArgs(
		"exec /usr/bin/getent passwd "+ShellQuote(user))...)
	if err != nil {
		return 0, fmt.Errorf("resolve account %q in container: %w\n%s", user, err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) != 7 || fields[0] == "" {
			continue
		}
		uid, uidErr := strconv.Atoi(fields[2])
		_, gidErr := strconv.Atoi(fields[3])
		if uidErr != nil || gidErr != nil ||
			(fields[5] != "" && !strings.HasPrefix(fields[5], "/")) ||
			(fields[6] != "" && !strings.HasPrefix(fields[6], "/")) {
			continue
		}
		return uid, nil
	}
	return 0, fmt.Errorf("NSS returned no valid passwd entry for %q", user)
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
