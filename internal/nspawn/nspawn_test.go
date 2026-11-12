package nspawn

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostyard/intuneme/internal/busproxy/busproxytest"
	"github.com/frostyard/intuneme/internal/nshelper"
)

type mockRunner struct {
	commands    []string
	fileContent string // captured from the source file in the last "install" command
	attachedErr error
	outputs     map[string]string
	errors      map[string]error
}

func (m *mockRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	m.commands = append(m.commands, cmd)
	// Capture the temp file content before WriteDisplayMarker deletes it.
	// sudo install <flags> <src> <dst> — src is the second-to-last arg.
	if name == "sudo" && len(args) >= 4 && args[0] == "install" {
		src := args[len(args)-2]
		if data, err := os.ReadFile(src); err == nil {
			m.fileContent = string(data)
		}
	}
	for prefix, err := range m.errors {
		if strings.HasPrefix(cmd, prefix) {
			return nil, err
		}
	}
	for prefix, out := range m.outputs {
		if strings.HasPrefix(cmd, prefix) {
			return []byte(out), nil
		}
	}
	return nil, nil
}

func (m *mockRunner) RunAttached(name string, args ...string) error {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	return m.attachedErr
}

func (m *mockRunner) RunBackground(name string, args ...string) error {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	return nil
}

func (m *mockRunner) LookPath(name string) (string, error) {
	return "/usr/bin/" + name, nil
}

func TestBuildBootArgs(t *testing.T) {
	sockets := []BindMount{
		{Host: "/run/user/1000/wayland-0", Container: "/run/host-wayland"},
	}
	args := BuildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", sockets, nil)

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--machine=intuneme") {
		t.Errorf("missing --machine flag in: %s", joined)
	}
	if !strings.Contains(joined, "--bind=/home/testuser/Intune:/home/testuser") {
		t.Errorf("missing home bind in: %s", joined)
	}
	if !strings.Contains(joined, "--bind=/tmp/.X11-unix") {
		t.Errorf("missing X11 bind in: %s", joined)
	}
	if !strings.Contains(joined, "--setenv=PATH="+StandardPATH) {
		t.Errorf("missing PATH env setup in: %s", joined)
	}
	if !strings.Contains(joined, "--bind=/run/user/1000/wayland-0:/run/host-wayland") {
		t.Errorf("missing wayland socket bind in: %s", joined)
	}
	if !strings.Contains(joined, "-b") {
		t.Errorf("missing -b (boot) flag in: %s", joined)
	}
}

func TestBuildBootArgs_DRIDevices(t *testing.T) {
	driDevices := []BindMount{
		{Host: "/dev/dri/card0", Container: "/dev/dri/card0"},
		{Host: "/dev/dri/renderD128", Container: "/dev/dri/renderD128"},
	}
	args := buildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", nil, driDevices, nil, nil)

	joined := strings.Join(args, " ")
	for _, dev := range driDevices {
		if !strings.Contains(joined, "--bind="+dev.Host) {
			t.Errorf("missing DRI bind for %s in: %s", dev.Host, joined)
		}
		if !strings.Contains(joined, "--property=DeviceAllow="+dev.Host+" rwm") {
			t.Errorf("missing DRI DeviceAllow rwm for %s in: %s", dev.Host, joined)
		}
	}
}

func TestBuildBootArgsNoSockets(t *testing.T) {
	args := BuildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", nil, nil)

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--machine=intuneme") {
		t.Errorf("missing --machine flag in: %s", joined)
	}
	if strings.Contains(joined, "host-wayland") {
		t.Errorf("unexpected wayland bind in: %s", joined)
	}
	if strings.Contains(joined, "host-pipewire") {
		t.Errorf("unexpected pipewire bind in: %s", joined)
	}
	if strings.Contains(joined, "host-pulse") {
		t.Errorf("unexpected pulse bind in: %s", joined)
	}
}

func TestDetectUdevDataBind(t *testing.T) {
	t.Run("existing directory becomes a read-only self bind", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "run", "udev", "data")
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatalf("create udev data directory: %v", err)
		}

		got, found, err := detectUdevDataBind(path)
		if err != nil {
			t.Fatalf("detectUdevDataBind() error: %v", err)
		}
		if !found {
			t.Fatal("detectUdevDataBind() found = false, want true")
		}
		if got != (BindMount{Host: path, Container: path, ReadOnly: true}) {
			t.Fatalf("detectUdevDataBind() = %+v", got)
		}
		args := buildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", []BindMount{got}, nil, nil, nil)
		if joined := strings.Join(args, " "); !strings.Contains(joined, "--bind-ro="+path+":"+path) {
			t.Fatalf("boot args missing read-only udev data bind: %s", joined)
		}
	})

	t.Run("missing directory is optional", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing")
		if _, found, err := detectUdevDataBind(path); err != nil || found {
			t.Fatalf("detectUdevDataBind() = found %v, error %v; want false, nil", found, err)
		}
	})

	t.Run("non-directory path is an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "udev-data")
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatalf("create file: %v", err)
		}

		if _, _, err := detectUdevDataBind(path); err == nil {
			t.Fatal("detectUdevDataBind() error = nil, want error for non-directory path")
		}
	})
}

func TestBuildShellArgs(t *testing.T) {
	args := BuildShellArgs("intuneme", "testuser")

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "shell") {
		t.Errorf("missing shell subcommand in: %s", joined)
	}

	if !strings.Contains(joined, "testuser@intuneme") {
		t.Errorf("missing user@machine in: %s", joined)
	}
	if !strings.Contains(joined, "/bin/bash --login") {
		t.Errorf("missing login shell in: %s", joined)
	}
}

func TestHimmelblauPAMAuthenticateUsesForegroundNsenter(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"machinectl show intuneme -p Leader --value": "12345\n",
		},
	}

	if err := HimmelblauPAMAuthenticate(r, "mi", ""); err != nil {
		t.Fatalf("HimmelblauPAMAuthenticate() error: %v", err)
	}

	const want = "sudo " + NsenterHelperPath + " exec exec /usr/bin/pamtester machine-shell 'mi' authenticate"
	if len(r.commands) != 1 || r.commands[0] != want {
		t.Fatalf("attached command = %q, want %q", r.commands, want)
	}
}

func TestHimmelblauPAMAuthenticateSetsFilteredSystemBusAddress(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"machinectl show intuneme -p Leader --value": "12345\n",
		},
	}

	if err := HimmelblauPAMAuthenticate(r, "mi", "unix:path=/run/intuneme/bluez-proxy/system-bus"); err != nil {
		t.Fatalf("HimmelblauPAMAuthenticate() error: %v", err)
	}

	const want = "sudo " + NsenterHelperPath + " exec export DBUS_SYSTEM_BUS_ADDRESS='unix:path=/run/intuneme/bluez-proxy/system-bus'; exec /usr/bin/pamtester machine-shell 'mi' authenticate"
	if len(r.commands) != 1 || r.commands[0] != want {
		t.Fatalf("attached command = %q, want %q", r.commands, want)
	}
}

func TestHimmelblauPAMAuthenticateReturnsFailure(t *testing.T) {
	wantErr := errors.New("authentication rejected")
	r := &mockRunner{
		attachedErr: wantErr,
		outputs: map[string]string{
			"machinectl show intuneme -p Leader --value": "12345\n",
		},
	}

	err := HimmelblauPAMAuthenticate(r, "mi", "")
	if !errors.Is(err, wantErr) {
		t.Fatalf("HimmelblauPAMAuthenticate() error = %v, want wrapped %v", err, wantErr)
	}
}

func TestUserUIDUsesContainerNSS(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"sudo " + NsenterHelperPath + " exec exec /usr/bin/getent passwd 'alice@example.com'": "alice@example.com:x:1000:1000:Alice:/home/alice@example.com:/bin/bash\n",
		},
	}

	uid, err := UserUID(r, "alice@example.com")
	if err != nil {
		t.Fatalf("UserUID() error: %v", err)
	}
	if uid != 1000 {
		t.Fatalf("UserUID() = %d, want 1000", uid)
	}
}

func TestUserUIDIgnoresPAMDiagnosticsInCombinedOutput(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"sudo " + NsenterHelperPath + " exec exec /usr/bin/getent passwd 'alice@example.com'": "2026-10-09T11:13:24.124903Z ERROR Unix socket stream setup error: connection refused\n" +
				"alice:x:1000:1000:Alice:/home/alice:/bin/bash\n",
		},
	}

	uid, err := UserUID(r, "alice@example.com")
	if err != nil {
		t.Fatalf("UserUID() error: %v", err)
	}
	if uid != 1000 {
		t.Fatalf("UserUID() = %d, want 1000", uid)
	}
}

func TestSessionBusReady(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"machinectl show intuneme -p Leader --value": "12345\n",
		},
	}
	if !SessionBusReady(r, 1000) {
		t.Fatal("SessionBusReady() = false, want true")
	}
	const want = "sudo " + NsenterHelperPath + " exec test -S '/run/user/1000/bus'"
	if len(r.commands) != 1 || r.commands[0] != want {
		t.Fatalf("session bus probe = %q", r.commands)
	}
}

func TestLeaderPID(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"machinectl show intuneme -p Leader --value": "12345\n",
		},
	}

	pid, err := LeaderPID(r, "intuneme")
	if err != nil {
		t.Fatalf("LeaderPID failed: %v", err)
	}
	if pid != "12345" {
		t.Fatalf("LeaderPID() = %q, want %q", pid, "12345")
	}
}

func TestMachineUnit(t *testing.T) {
	r := &mockRunner{
		outputs: map[string]string{
			"machinectl show intuneme -p Unit --value": "intuneme.scope\n",
		},
	}

	unit, err := MachineUnit(r, "intuneme")
	if err != nil {
		t.Fatalf("MachineUnit failed: %v", err)
	}
	if unit != "intuneme.scope" {
		t.Fatalf("MachineUnit() = %q, want %q", unit, "intuneme.scope")
	}
}

func TestHostDisplay_UsesEnv(t *testing.T) {
	// An empty DISPLAY falls back to :0.
	t.Setenv("DISPLAY", "")
	if got := HostDisplay(); got != ":0" {
		t.Errorf("HostDisplay() with empty DISPLAY = %q, want %q", got, ":0")
	}

	// A non-local DISPLAY is returned as is: it names another host, so the
	// local socket check must not run and the result cannot depend on which
	// X11 sockets this host happens to have.
	t.Setenv("DISPLAY", "example:99")
	if got := HostDisplay(); got != "example:99" {
		t.Errorf("HostDisplay() with DISPLAY=example:99 = %q, want %q", got, "example:99")
	}
}

// TestHostDisplay_SocketLookup exercises the socket check and fallback through
// the package-private seam with a test-owned directory. The earlier assertion
// called the exported HostDisplay with DISPLAY=:99 and expected the :0
// fallback, which failed on a host with a live X99 socket: the lookup found the
// real socket and returned :99. A test-owned directory keeps each case
// independent of the test host's own X11 sockets.
func TestHostDisplay_SocketLookup(t *testing.T) {
	tests := []struct {
		name    string
		display string
		socket  string // file to create in the fixture directory; "" for none
		want    string
	}{
		{"empty display falls back", "", "", ":0"},
		{"missing socket falls back", ":99", "", ":0"},
		{"present socket is kept", ":99", "X99", ":99"},
		{"screen suffix uses the bare display socket", ":99.0", "X99", ":99.0"},
		{"screen suffix with missing socket falls back", ":99.0", "", ":0"},
		{"non-local display is not socket-checked", "example:99", "", "example:99"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.socket != "" {
				if err := os.WriteFile(filepath.Join(dir, tt.socket), nil, 0o600); err != nil {
					t.Fatalf("create fixture socket: %v", err)
				}
			}
			if got := hostDisplay(tt.display, dir); got != tt.want {
				t.Errorf("hostDisplay(%q, fixture) = %q, want %q", tt.display, got, tt.want)
			}
		})
	}
}

func TestWriteDisplayMarker(t *testing.T) {
	tmpDir := t.TempDir()

	r := &mockRunner{}
	if err := WriteDisplayMarker(r, tmpDir, ":1"); err != nil {
		t.Fatalf("WriteDisplayMarker failed: %v", err)
	}

	// Verify sudo install was called targeting the correct path
	if len(r.commands) != 1 {
		t.Fatalf("expected 1 command, got %d: %v", len(r.commands), r.commands)
	}
	cmd := r.commands[0]
	wantSuffix := filepath.Join(tmpDir, "etc", "intuneme-host-display")
	if !strings.Contains(cmd, "sudo install -m 0644") {
		t.Errorf("expected sudo install command, got: %s", cmd)
	}
	if !strings.HasSuffix(cmd, wantSuffix) {
		t.Errorf("command should target %s, got: %s", wantSuffix, cmd)
	}

	// Verify the temp file contained the correct marker content
	wantContent := "DISPLAY=:1\n"
	if r.fileContent != wantContent {
		t.Errorf("marker content = %q, want %q", r.fileContent, wantContent)
	}
}

func TestWriteDisplayMarker_InvalidDisplay(t *testing.T) {
	r := &mockRunner{}
	tests := []string{
		"; rm -rf /",
		"$(whoami)",
		":1\nMALICIOUS=true",
		"`id`",
		"",
	}
	for _, display := range tests {
		if err := WriteDisplayMarker(r, t.TempDir(), display); err == nil {
			t.Errorf("expected error for display %q, got nil", display)
		}
	}
}

func TestDetectHostSockets_PulseAudio(t *testing.T) {
	sockets := []BindMount{
		{Host: "/run/user/1000/pulse/native", Container: "/run/host-pulse"},
	}
	args := BuildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", sockets, nil)

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--bind=/run/user/1000/pulse/native:/run/host-pulse") {
		t.Errorf("missing pulse socket bind in: %s", joined)
	}
}

func TestBuildBootArgs_NvidiaDevices(t *testing.T) {
	nvidiaDevs := []BindMount{
		{Host: "/dev/nvidia0", Container: "/dev/nvidia0"},
		{Host: "/dev/nvidiactl", Container: "/dev/nvidiactl"},
	}
	args := BuildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", nil, nvidiaDevs)

	joined := strings.Join(args, " ")
	// Verify device binds.
	if !strings.Contains(joined, "--bind=/dev/nvidia0") {
		t.Errorf("missing nvidia0 bind in: %s", joined)
	}
	if !strings.Contains(joined, "--bind=/dev/nvidiactl") {
		t.Errorf("missing nvidiactl bind in: %s", joined)
	}
	// Verify DeviceAllow properties.
	if !strings.Contains(joined, "--property=DeviceAllow=/dev/nvidia0 rwm") {
		t.Errorf("missing DeviceAllow for nvidia0 in: %s", joined)
	}
	if !strings.Contains(joined, "--property=DeviceAllow=/dev/nvidiactl rwm") {
		t.Errorf("missing DeviceAllow for nvidiactl in: %s", joined)
	}
}

func TestBuildBootArgs_ReadOnlyBinds(t *testing.T) {
	sockets := []BindMount{
		{Host: "/usr/lib/x86_64-linux-gnu", Container: "/run/host-nvidia/0", ReadOnly: true},
		{Host: "/usr/share/vulkan/icd.d/nvidia_icd.json", Container: "/usr/share/vulkan/icd.d/nvidia_icd.json", ReadOnly: true},
		{Host: "/run/user/1000/wayland-0", Container: "/run/host-wayland"},
	}
	args := BuildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", sockets, nil)

	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--bind-ro=/usr/lib/x86_64-linux-gnu:/run/host-nvidia/0") {
		t.Errorf("missing read-only bind for nvidia lib dir in: %s", joined)
	}
	if !strings.Contains(joined, "--bind-ro=/usr/share/vulkan/icd.d/nvidia_icd.json:/usr/share/vulkan/icd.d/nvidia_icd.json") {
		t.Errorf("missing read-only bind for ICD file in: %s", joined)
	}
	if !strings.Contains(joined, "--bind=/run/user/1000/wayland-0:/run/host-wayland") {
		t.Errorf("missing writable bind for wayland socket in: %s", joined)
	}
}

func TestBuildBootArgs_BlockDevices(t *testing.T) {
	blockDevices := []BindMount{
		{Host: "/dev/sda", Container: "/dev/sda"},
		{Host: "/dev/nvme0n1", Container: "/dev/nvme0n1"},
	}
	args := buildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", nil, nil, blockDevices, nil)

	joined := strings.Join(args, " ")
	for _, dev := range blockDevices {
		if !strings.Contains(joined, "--bind-ro="+dev.Host) {
			t.Errorf("missing block device bind for %s in: %s", dev.Host, joined)
		}
		if !strings.Contains(joined, "--property=DeviceAllow="+dev.Host+" r") {
			t.Errorf("missing block device DeviceAllow r for %s in: %s", dev.Host, joined)
		}
	}
}

func TestBuildBootArgs_NoNvidiaDevices(t *testing.T) {
	args := buildBootArgs("/tmp/rootfs", "intuneme", "/home/testuser/Intune", "/home/testuser", nil, nil, nil, nil)

	joined := strings.Join(args, " ")
	if strings.Contains(joined, "DeviceAllow=/dev/nvidia") {
		t.Errorf("unexpected Nvidia DeviceAllow in args with no Nvidia devices: %s", joined)
	}
	if strings.Contains(joined, "nvidia") {
		t.Errorf("unexpected nvidia reference in args with no Nvidia devices: %s", joined)
	}
}

func TestBuildNsenterArgs(t *testing.T) {
	args := buildNsenterArgs("echo hi")
	want := []string{NsenterHelperPath, "exec", "echo hi"}
	if len(args) != len(want) {
		t.Fatalf("expected %d args, got %d: %v", len(want), len(args), args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("arg %d = %q, want %q", i, args[i], want[i])
		}
	}
	// The caller must never supply the target PID. The helper resolves it.
	for _, a := range args {
		if _, err := strconv.Atoi(a); err == nil {
			t.Errorf("nsenter args must not contain a caller-supplied pid, got %q", a)
		}
	}
	// sudo-rs forbids interior wildcards; the helper indirection must keep the
	// argv free of any "*".
	for _, a := range args {
		if strings.Contains(a, "*") {
			t.Errorf("nsenter args must not contain wildcards, got %q", a)
		}
	}
}

func TestExecDoesNotResolveLeader(t *testing.T) {
	r := &mockRunner{}
	if err := Exec(r, 1000, "echo hi"); err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if len(r.commands) != 1 {
		t.Fatalf("expected one helper invocation, got: %v", r.commands)
	}
	if !strings.HasPrefix(r.commands[0], "sudo "+NsenterHelperPath+" ") {
		t.Errorf("expected helper invocation, got: %s", r.commands[0])
	}
	for _, c := range r.commands {
		if strings.HasPrefix(c, "machinectl show") {
			t.Errorf("Exec must not resolve the leader itself: %s", c)
		}
	}
}

func TestEnsureBindProbeDoesNotResolveLeader(t *testing.T) {
	r := &mockRunner{}
	if err := EnsureBind(r, "/tmp/host", "/opt/intuneme-mcp/server"); err != nil {
		t.Fatalf("EnsureBind failed: %v", err)
	}
	if len(r.commands) == 0 {
		t.Fatal("expected commands")
	}
	if !strings.HasPrefix(r.commands[0], "sudo "+NsenterHelperPath+" ") {
		t.Errorf("expected helper probe, got: %s", r.commands[0])
	}
	for _, c := range r.commands {
		if strings.HasPrefix(c, "machinectl show") {
			t.Errorf("EnsureBind must not resolve the leader itself: %s", c)
		}
	}
}

func TestCheckRuntimeBindNeverCreatesMounts(t *testing.T) {
	r := &mockRunner{}
	if err := CheckRuntimeBind(r, "/run/intuneme/bluez-proxy/.intuneme-bound"); err != nil {
		t.Fatal(err)
	}
	const want = "sudo " + NsenterHelperPath + " exec test -f '/run/intuneme/bluez-proxy/.intuneme-bound'"
	if len(r.commands) != 1 || r.commands[0] != want {
		t.Fatalf("runtime bind check = %v, want only %q", r.commands, want)
	}
}

func TestCheckRuntimeBindFailsWithoutFallback(t *testing.T) {
	r := &deniedStopRunner{}
	err := CheckRuntimeBind(r, "/run/intuneme/bluez-proxy/.intuneme-bound")
	if err == nil || !strings.Contains(err.Error(), "stop and start") {
		t.Fatalf("missing bind error = %v", err)
	}
	if len(r.commands) != 1 {
		t.Fatalf("helper failure attempted a fallback: %v", r.commands)
	}
}

// deregisteringRunner reports the machine as registered for the first
// showsBeforeGone `machinectl show` calls, then as gone.
type deregisteringRunner struct {
	mockRunner
	showsBeforeGone int
	shows           int
}

func (d *deregisteringRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	d.commands = append(d.commands, cmd)
	if strings.HasPrefix(cmd, "machinectl show ") {
		d.shows++
		if d.shows > d.showsBeforeGone {
			return nil, errors.New("no machine 'intuneme' known")
		}
	}
	return nil, nil
}

func TestStopAndWaitBlocksUntilDeregistered(t *testing.T) {
	old := machineHelperExists
	machineHelperExists = func() bool { return true }
	t.Cleanup(func() { machineHelperExists = old })
	r := &deregisteringRunner{showsBeforeGone: 3}
	if err := StopAndWait(r, "intuneme", time.Millisecond, 60); err != nil {
		t.Fatalf("StopAndWait: %v", err)
	}
	if r.commands[0] != "sudo "+nshelper.MachineHelperPath+" stop" {
		t.Errorf("expected helper stop first, got %q", r.commands[0])
	}
	// It must keep polling past the point where the machine is still
	// registered; returning after the first probe is the rootfs-deletion race.
	if r.shows != 4 {
		t.Errorf("expected 4 registration probes, got %d", r.shows)
	}
}

func TestStopAndWaitTimesOut(t *testing.T) {
	// showsBeforeGone larger than maxAttempts: the machine never deregisters.
	r := &deregisteringRunner{showsBeforeGone: 100}
	err := StopAndWait(r, "intuneme", time.Millisecond, 3)
	if err == nil {
		t.Fatal("expected timeout error when the machine never deregisters")
	}
	if !strings.Contains(err.Error(), "did not stop") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestHostWaylandSocket covers the socket names real compositors pick. Mutter
// lands on wayland-0, Sway and Hyprland commonly on wayland-1, and the
// protocol also permits an absolute path.
func TestHostWaylandSocket(t *testing.T) {
	tests := []struct {
		name           string
		waylandDisplay string
		want           string
	}{
		{"unset falls back to wayland-0", "", "/run/user/1000/wayland-0"},
		{"mutter", "wayland-0", "/run/user/1000/wayland-0"},
		{"sway and hyprland", "wayland-1", "/run/user/1000/wayland-1"},
		{"absolute path used as-is", "/tmp/custom/wayland-9", "/tmp/custom/wayland-9"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WAYLAND_DISPLAY", tt.waylandDisplay)
			if got := HostWaylandSocket("/run/user/1000"); got != tt.want {
				t.Errorf("HostWaylandSocket() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStopUpgradeFallbackAuthenticates(t *testing.T) {
	old := machineHelperExists
	machineHelperExists = func() bool { return false }
	t.Cleanup(func() { machineHelperExists = old })
	r := &mockRunner{}
	if err := Stop(r, "intuneme"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(r.commands, "\n")
	if got != "sudo -v\nsudo machinectl poweroff intuneme" {
		t.Fatalf("unsafe fallback: %s", got)
	}
}

type deniedStopRunner struct {
	mockRunner
	authDenied bool
}

func (r *deniedStopRunner) RunAttached(name string, args ...string) error {
	r.commands = append(r.commands, name+" "+strings.Join(args, " "))
	if r.authDenied {
		return errors.New("authentication denied")
	}
	return nil
}
func (r *deniedStopRunner) Run(name string, args ...string) ([]byte, error) {
	r.commands = append(r.commands, name+" "+strings.Join(args, " "))
	return nil, errors.New("helper rejected target")
}
func TestStopDoesNotBypassDeniedAuthorization(t *testing.T) {
	old := machineHelperExists
	t.Cleanup(func() { machineHelperExists = old })
	machineHelperExists = func() bool { return false }
	r := &deniedStopRunner{authDenied: true}
	if err := Stop(r, "intuneme"); err == nil {
		t.Fatal("ignored authentication failure")
	}
	if len(r.commands) != 1 || r.commands[0] != "sudo -v" {
		t.Fatalf("ran poweroff without authentication: %v", r.commands)
	}
	machineHelperExists = func() bool { return true }
	r = &deniedStopRunner{}
	if err := Stop(r, "intuneme"); err == nil {
		t.Fatal("ignored helper rejection")
	}
	if len(r.commands) != 1 || r.commands[0] != "sudo "+nshelper.MachineHelperPath+" stop" {
		t.Fatalf("bypassed helper: %v", r.commands)
	}
}

// The launch prologue must wait for the container user's session bus, bounded:
// an extension launch can arrive while start is still enabling linger, or while
// user@<uid> is still starting. Session setup needs the bus for the D-Bus
// activation environment and the keyring unlock.
func TestSessionEnvScriptWaitsForUserBus(t *testing.T) {
	script := buildSessionEnvScript(1000)
	wait := userBusWaitScript(sessionBusWaitAttempts)
	if !strings.Contains(script, wait) {
		t.Fatalf("session env script does not wait for the user bus:\n%s", script)
	}
	// 30 s of retries must match the linger retry window in cmd/start.go.
	if sessionBusWaitAttempts != 150 {
		t.Errorf("sessionBusWaitAttempts = %d, want 150 (30 s)", sessionBusWaitAttempts)
	}
	if !strings.Contains(wait, "not ready after 30 s") {
		t.Errorf("bus wait message does not state 30 s:\n%s", wait)
	}
	idxWait := strings.Index(script, wait)
	idxRuntimeDir := strings.Index(script, "export XDG_RUNTIME_DIR=")
	if idxRuntimeDir < 0 {
		t.Fatalf("XDG_RUNTIME_DIR is not exported:\n%s", script)
	}
	idxSetup := strings.Index(script, "/usr/local/bin/intuneme-session-setup >&2")
	if idxSetup < 0 {
		t.Fatalf("session setup call missing:\n%s", script)
	}
	if idxWait < idxRuntimeDir {
		t.Error("bus wait must come after XDG_RUNTIME_DIR is exported")
	}
	if idxWait > idxSetup {
		t.Error("bus wait must come before session setup runs")
	}
	// ExecForeground shares this prologue and needs stdout for JSON-RPC.
	echo := "echo \"intuneme: the container user session bus"
	if !strings.Contains(wait, echo) {
		t.Errorf("bus wait message missing:\n%s", wait)
	}
	for _, line := range strings.Split(wait, "\n") {
		if strings.Contains(line, "echo") && !strings.Contains(line, ">&2") {
			t.Errorf("bus wait writes to stdout: %s", line)
		}
	}
	if !strings.Contains(wait, "exit 1") {
		t.Errorf("bus wait must fail the launch, not continue without the bus:\n%s", wait)
	}
}

// runShell runs a shell snippet with bash and returns stdout, stderr and the
// exit error. XDG_RUNTIME_DIR points at a short temp dir: a unix socket path is
// limited to about 108 bytes.
func runShell(t *testing.T, script string, dir string, during func()) (string, string, error) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not available")
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+dir)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bash: %v", err)
	}
	if during != nil {
		during()
	}
	err := cmd.Wait()
	return stdout.String(), stderr.String(), err
}

// A launch with no session bus must fail, and only on stderr: a foreground
// stdio server uses stdout for JSON-RPC.
func TestUserBusWaitTimesOut(t *testing.T) {
	dir, err := os.MkdirTemp("", "ibw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	stdout, stderr, err := runShell(t, userBusWaitScript(3)+"\necho launched", dir, nil)
	if err == nil {
		t.Fatal("bus wait timed out but the launch went on")
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "session bus") {
		t.Errorf("stderr does not explain the failure: %q", stderr)
	}
}

func TestUserBusWaitRejectsUnresponsiveSocket(t *testing.T) {
	for _, binary := range []string{"timeout", "busctl"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s not available", binary)
		}
	}
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			dir, err := os.MkdirTemp("", "ibw")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "bus"), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			listener.SetUnlinkOnClose(false)
			t.Cleanup(func() { _ = listener.Close() })
			if stale {
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
			}
			started := time.Now()
			stdout, stderr, err := runShell(t, userBusWaitScript(3)+"\necho launched", dir, nil)
			if err == nil || stdout != "" || !strings.Contains(stderr, "session bus") {
				t.Fatalf("unresponsive socket allowed launch: stdout=%q stderr=%q error=%v", stdout, stderr, err)
			}
			if elapsed := time.Since(started); elapsed < 500*time.Millisecond || elapsed > 2*time.Second {
				t.Fatalf("bus wait did not respect its 600ms budget: %v", elapsed)
			}
		})
	}
}

// Linger setup or user@<uid> can finish while the launch is waiting: a bus that
// appears during the wait must let the launch continue.
func TestUserBusWaitSeesLateBus(t *testing.T) {
	if _, err := exec.LookPath("busctl"); err != nil {
		t.Skip("busctl not available")
	}
	socket, _ := busproxytest.StartBus(t)
	dir, err := os.MkdirTemp("", "ibw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	stdout, stderr, err := runShell(t, userBusWaitScript(50)+"\necho launched", dir, func() {
		time.Sleep(300 * time.Millisecond)
		if err := os.Symlink(socket, filepath.Join(dir, "bus")); err != nil {
			t.Errorf("expose private session bus: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("late bus did not unblock the launch: %v, stderr %q", err, stderr)
	}
	if strings.TrimSpace(stdout) != "launched" {
		t.Errorf("stdout = %q, want launched", stdout)
	}
}

// failingExecRunner models the helper exiting non-zero after the prologue wrote
// its reason to stderr, which the runner hands back as output.
type failingExecRunner struct {
	mockRunner
	output string
}

func (r *failingExecRunner) Run(name string, args ...string) ([]byte, error) {
	r.commands = append(r.commands, name+" "+strings.Join(args, " "))
	return []byte(r.output), errors.New("exit status 1")
}

// A failed launch must tell the user why: the prologue writes the reason to
// stderr, which comes back as the runner's output.
func TestExecReportsPrologueOutput(t *testing.T) {
	const message = "intuneme: the container user session bus ($XDG_RUNTIME_DIR/bus) is not ready after 30 s; run 'intuneme start' and try again"
	r := &failingExecRunner{output: message}
	err := Exec(r, 1000, "microsoft-edge")
	if err == nil {
		t.Fatal("failed launch reported as success")
	}
	if !strings.Contains(err.Error(), message) {
		t.Fatalf("error lost the prologue output: %v", err)
	}
	if !strings.Contains(err.Error(), "exec in container failed") {
		t.Fatalf("error lost its context: %v", err)
	}
}

// Without output the error stays short.
func TestExecErrorWithoutOutput(t *testing.T) {
	r := &failingExecRunner{}
	if err := Exec(r, 1000, "microsoft-edge"); err == nil {
		t.Fatal("failed launch reported as success")
	} else if strings.HasSuffix(err.Error(), ": ") {
		t.Fatalf("error has an empty output tail: %v", err)
	}
}

// Exec marks a session bus timeout for errors.Is, and only that failure; the
// error text is the same as a plain wrapped error.
func TestExecSessionBusTimeoutSentinel(t *testing.T) {
	busOutput := "intuneme: the container user session bus (/run/user/1000/bus) is not ready after 30 s; run 'intuneme start' and try again\n"
	otherUID := "intuneme: the container user session bus (/run/user/1001/bus) is not ready after 30 s; run 'intuneme start' and try again\n"
	// sudo quotes the submitted command, and the script holds the echo line
	// of the diagnostic: a policy denial is not a timeout.
	denial := "Sorry, user brian is not allowed to execute '" + NsenterHelperPath + " exec " +
		buildSessionEnvScript(1000) + "\nnohup microsoft-edge >/dev/null 2>&1 &' as root on host.\n"
	echoed := "echo intuneme: the container user session bus (/run/user/1000/bus) is not ready after 30 s; run 'intuneme start' and try again\n"
	tests := []struct {
		name, output string
		timeout      bool
	}{
		{"bus timeout", busOutput, true},
		{"bus timeout among other lines", "session setup: warning\n  " + busOutput + "more\n", true},
		{"bus timeout for another uid", otherUID, false},
		{"sudo denial quoting the script", denial, false},
		{"echo line", echoed, false},
		{"diagnostic with a trailing word", strings.TrimSpace(busOutput) + " x\n", false},
		{"sudo password", "sudo: a password is required\n", false},
		{"no output", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Exec(&failingExecRunner{output: tt.output}, 1000, "microsoft-edge")
			if err == nil {
				t.Fatal("failed launch reported as success")
			}
			want := "exec in container failed: exit status 1"
			if msg := strings.TrimSpace(tt.output); msg != "" {
				want += ": " + msg
			}
			if err.Error() != want {
				t.Errorf("error = %q, want %q", err.Error(), want)
			}
			if got := errors.Is(err, ErrSessionBusTimeout); got != tt.timeout {
				t.Errorf("errors.Is(err, ErrSessionBusTimeout) = %v, want %v", got, tt.timeout)
			}
			if errors.Unwrap(errors.Unwrap(err)) == nil {
				t.Errorf("error no longer wraps the runner error: %#v", err)
			}
		})
	}
}

// The real prologue's diagnostic, for the uid of the launch, is what Exec
// matches: the script and the matcher cannot drift.
func TestUserBusWaitDiagnosticMatches(t *testing.T) {
	const uid = 4242424
	// /run/user/4242424 does not exist, so the wait times out.
	_, stderr, err := runShell(t, userBusWaitScript(1), "/run/user/"+strconv.Itoa(uid), nil)
	if err == nil {
		t.Fatal("bus wait did not time out")
	}
	if !isSessionBusTimeout([]byte(stderr), uid) {
		t.Errorf("diagnostic %q does not match for uid %d", stderr, uid)
	}
	if isSessionBusTimeout([]byte(stderr), uid+1) {
		t.Errorf("diagnostic %q matches another uid", stderr)
	}
}

// The app launch script must set XDG_SESSION_TYPE itself: it runs
// intuneme-session-setup as a child process, whose exports are lost.
// Without it, WebRTC in Edge falls back to X11 capture and shares only tabs.
func TestSessionEnvScriptSetsWaylandSessionType(t *testing.T) {
	script := buildSessionEnvScript(1000)
	want := "if [ -S /run/host-wayland ]; then\n    export XDG_SESSION_TYPE=wayland\nfi"
	if !strings.Contains(script, want) {
		t.Errorf("session env script does not set XDG_SESSION_TYPE:\n%s", script)
	}
	if strings.Index(script, want) > strings.Index(script, "/usr/local/bin/intuneme-session-setup >&2") {
		t.Error("XDG_SESSION_TYPE must be set in the launch script, not only by the session-setup child")
	}
}
