package udev

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/frostyard/intuneme/internal/nspawn"
)

type mockRunner struct {
	commands []string
	outputs  map[string]string // key: command prefix -> output
	errors   map[string]error  // key: command prefix -> error
}

func newMockRunner() *mockRunner {
	return &mockRunner{
		outputs: make(map[string]string),
		errors:  make(map[string]error),
	}
}

func (m *mockRunner) Run(name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	m.commands = append(m.commands, cmd)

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
	return nil
}

func (m *mockRunner) RunBackground(name string, args ...string) error {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	return nil
}

func (m *mockRunner) LookPath(name string) (string, error) {
	return "/usr/bin/" + name, nil
}

func (m *mockRunner) hasCommand(prefix string) bool {
	for _, cmd := range m.commands {
		if strings.HasPrefix(cmd, prefix) {
			return true
		}
	}
	return false
}

func TestRulesContent(t *testing.T) {
	content := RulesContent()

	checks := []string{
		`ATTR{idVendor}=="1050"`,
		// USB remove must not depend on udev-db properties (issue: stale
		// /dev/bus/usb nodes left in the container after re-enumeration).
		`ENV{DEVTYPE}=="usb_device", ENV{PRODUCT}=="1050/*"`,
		`remove /dev/bus/usb/%E{BUSNUM}/%E{DEVNUM}`,
		ScriptDir + "/" + ScriptName,
		`SUBSYSTEM=="usb"`,
		`SUBSYSTEM=="hidraw"`,
		`ACTION=="add"`,
		`ACTION=="remove"`,
	}
	for _, want := range checks {
		if !strings.Contains(content, want) {
			t.Errorf("rules content missing %q", want)
		}
	}
}

func TestScriptContent(t *testing.T) {
	content := ScriptContent("testmachine")

	if !strings.Contains(content, `MACHINE="testmachine"`) {
		t.Error("script content missing machine name")
	}
	if !strings.Contains(content, "#!/bin/bash") {
		t.Error("script content missing shebang")
	}
	if !strings.Contains(content, "nsenter") {
		t.Error("script content missing nsenter")
	}
	if !strings.Contains(content, "mknod") {
		t.Error("script content missing mknod")
	}
	if !strings.Contains(content, StateDir) {
		t.Errorf("script content missing state dir %s", StateDir)
	}
	// The cgroup scope unit must be resolved via machined, not guessed:
	// systemd v256+ names nspawn's scope "<machine>.scope", not
	// "machine-<machine>.scope". A wrong unit name makes set-property fail
	// and every open() of the forwarded device return EPERM in the container.
	if !strings.Contains(content, `machinectl show "$MACHINE" -p Unit --value`) {
		t.Error("script content must resolve the scope unit via machinectl show -p Unit")
	}
	if strings.Contains(content, `machine-${MACHINE}.scope`) {
		t.Error("script content must not hard-code machine-<name>.scope")
	}
	if !strings.Contains(content, `systemctl set-property "$UNIT" DevicePolicy=auto "DeviceAllow=$DEVNODE rwm"`) {
		t.Error("script content missing DeviceAllow set-property on resolved unit")
	}
	// Video/media devices should get restrictive permissions.
	if !strings.Contains(content, "chgrp video") {
		t.Error("script content missing chgrp video for video devices")
	}
	if !strings.Contains(content, "chmod 0660") {
		t.Error("script content missing chmod 0660 for video devices")
	}
}

func TestScriptContentDifferentMachines(t *testing.T) {
	c1 := ScriptContent("machine-a")
	c2 := ScriptContent("machine-b")

	if !strings.Contains(c1, `MACHINE="machine-a"`) {
		t.Error("machine-a not templated")
	}
	if !strings.Contains(c2, `MACHINE="machine-b"`) {
		t.Error("machine-b not templated")
	}
	if c1 == c2 {
		t.Error("script content should differ for different machines")
	}
}

func TestInstall(t *testing.T) {
	r := newMockRunner()
	err := Install(r, "intuneme")
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	// Verify script dir creation.
	if !r.hasCommand("sudo mkdir -p " + ScriptDir) {
		t.Error("missing mkdir for script dir")
	}

	// Verify sudo install calls for script and rules.
	installCount := 0
	for _, cmd := range r.commands {
		if strings.HasPrefix(cmd, "sudo install") {
			installCount++
		}
	}
	if installCount != 3 {
		t.Errorf("expected 3 sudo install calls (script + yubikey rule + video rule), got %d", installCount)
	}

	// Verify udevadm reload.
	if !r.hasCommand("sudo udevadm control --reload-rules") {
		t.Error("missing udevadm reload")
	}
}

func TestInstallError(t *testing.T) {
	r := newMockRunner()
	r.errors["sudo mkdir"] = fmt.Errorf("permission denied")

	err := Install(r, "intuneme")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "script dir") {
		t.Errorf("expected script dir error, got: %v", err)
	}
}

func TestRemoveGraceful(t *testing.T) {
	// Remove should succeed even when called multiple times or on a clean system.
	r := newMockRunner()
	err := remove(r, func(string) bool { return false })
	if err != nil {
		t.Fatalf("Remove failed: %v", err)
	}

	// A second remove should also succeed (idempotent).
	r2 := newMockRunner()
	err = remove(r2, func(string) bool { return false })
	if err != nil {
		t.Fatalf("second Remove failed: %v", err)
	}
}

func TestRulesPath(t *testing.T) {
	got := RulesPath()
	want := "/run/udev/rules.d/70-intuneme-yubikey.rules"
	if got != want {
		t.Errorf("RulesPath() = %q, want %q", got, want)
	}
}

func TestVideoRulesPath(t *testing.T) {
	got := VideoRulesPath()
	want := "/run/udev/rules.d/70-intuneme-video.rules"
	if got != want {
		t.Errorf("VideoRulesPath() = %q, want %q", got, want)
	}
}

func TestVideoRulesContent(t *testing.T) {
	content := VideoRulesContent()

	checks := []string{
		ScriptDir + "/" + ScriptName,
		`SUBSYSTEM=="video4linux"`,
		`SUBSYSTEM=="media"`,
		`KERNEL=="video*"`,
		`KERNEL=="media*"`,
		`ACTION=="add"`,
		`ACTION=="remove"`,
		"/dev/%k",
	}
	for _, want := range checks {
		if !strings.Contains(content, want) {
			t.Errorf("video rules content missing %q", want)
		}
	}
}

func TestScriptPath(t *testing.T) {
	got := ScriptPath()
	want := "/usr/local/lib/intuneme/usb-hotplug"
	if got != want {
		t.Errorf("ScriptPath() = %q, want %q", got, want)
	}
}

func TestForwardDevice(t *testing.T) {
	r := newMockRunner()
	r.outputs["machinectl show intuneme -p Leader --value"] = "12345"
	r.outputs["machinectl show intuneme -p Unit --value"] = "intuneme.scope"
	r.outputs["stat -c"] = "0xbd 0x9"

	err := ForwardDevice(r, "intuneme", "/dev/bus/usb/003/009")
	if err != nil {
		t.Fatalf("ForwardDevice failed: %v", err)
	}

	// Should set cgroup for USB devices too (runtime DeviceAllow is additive).
	if !r.hasCommand("sudo systemctl set-property intuneme.scope DevicePolicy=auto DeviceAllow=/dev/bus/usb/003/009 rwm") {
		t.Error("missing cgroup set-property for USB device")
	}

	// Should call mknod.
	if !r.hasCommand("sudo nsenter") {
		t.Error("missing nsenter call")
	}
}

func TestForwardDeviceHidraw(t *testing.T) {
	r := newMockRunner()
	r.outputs["machinectl show intuneme -p Leader --value"] = "12345"
	r.outputs["machinectl show intuneme -p Unit --value"] = "intuneme.scope"
	r.outputs["stat -c"] = "0xa 0x3"

	err := ForwardDevice(r, "intuneme", "/dev/hidraw3")
	if err != nil {
		t.Fatalf("ForwardDevice failed: %v", err)
	}

	// Should set cgroup for hidraw device.
	if !r.hasCommand("sudo systemctl set-property intuneme.scope DevicePolicy=auto DeviceAllow=/dev/hidraw3 rwm") {
		t.Error("missing cgroup set-property for hidraw")
	}
}

func TestForwardDeviceContainerNotRunning(t *testing.T) {
	r := newMockRunner()
	r.errors["machinectl show"] = fmt.Errorf("machine not found")

	err := ForwardDevice(r, "intuneme", "/dev/bus/usb/003/009")
	if err == nil {
		t.Fatal("expected error when container not running")
	}
}

func TestForwardDeviceVideoPermissions(t *testing.T) {
	r := newMockRunner()
	r.outputs["machinectl show intuneme -p Leader --value"] = "12345"
	r.outputs["machinectl show intuneme -p Unit --value"] = "intuneme.scope"
	r.outputs["stat -c"] = "0x51 0x0"

	err := ForwardDevice(r, "intuneme", "/dev/video0")
	if err != nil {
		t.Fatalf("ForwardDevice failed: %v", err)
	}

	// Video devices should use chgrp video + chmod 0660.
	if !r.hasCommand("sudo nsenter -t 12345 -m -- /usr/bin/env PATH=" + nspawn.StandardPATH + " chgrp video /dev/video0") {
		t.Error("missing chgrp video for video device")
	}
	if !r.hasCommand("sudo nsenter -t 12345 -m -- /usr/bin/env PATH=" + nspawn.StandardPATH + " chmod 0660 /dev/video0") {
		t.Error("missing chmod 0660 for video device")
	}
	// Should NOT use 0666 for video devices.
	if r.hasCommand("sudo nsenter -t 12345 -m -- /usr/bin/env PATH=" + nspawn.StandardPATH + " chmod 0666 /dev/video0") {
		t.Error("video device should not use 0666")
	}
}

func TestForwardDeviceMediaPermissions(t *testing.T) {
	r := newMockRunner()
	r.outputs["machinectl show intuneme -p Leader --value"] = "12345"
	r.outputs["machinectl show intuneme -p Unit --value"] = "intuneme.scope"
	r.outputs["stat -c"] = "0x51 0x1"

	err := ForwardDevice(r, "intuneme", "/dev/media0")
	if err != nil {
		t.Fatalf("ForwardDevice failed: %v", err)
	}

	// Media devices should also use chgrp video + chmod 0660.
	if !r.hasCommand("sudo nsenter -t 12345 -m -- /usr/bin/env PATH=" + nspawn.StandardPATH + " chgrp video /dev/media0") {
		t.Error("missing chgrp video for media device")
	}
	if !r.hasCommand("sudo nsenter -t 12345 -m -- /usr/bin/env PATH=" + nspawn.StandardPATH + " chmod 0660 /dev/media0") {
		t.Error("missing chmod 0660 for media device")
	}
}

func TestIsVideoDevice(t *testing.T) {
	tests := []struct {
		devnode string
		want    bool
	}{
		{"/dev/video0", true},
		{"/dev/video1", true},
		{"/dev/media0", true},
		{"/dev/media1", true},
		{"/dev/bus/usb/003/009", false},
		{"/dev/hidraw3", false},
	}
	for _, tt := range tests {
		if got := isVideoDevice(tt.devnode); got != tt.want {
			t.Errorf("isVideoDevice(%q) = %v, want %v", tt.devnode, got, tt.want)
		}
	}
}

func TestUSBDevNodePath(t *testing.T) {
	tests := []struct {
		bus, dev int
		want     string
	}{
		{3, 9, "/dev/bus/usb/003/009"},
		{1, 1, "/dev/bus/usb/001/001"},
		{0, 0, "/dev/bus/usb/000/000"},
		{10, 100, "/dev/bus/usb/010/100"},
		{255, 128, "/dev/bus/usb/255/128"},
	}
	for _, tt := range tests {
		got := usbDevNodePath(tt.bus, tt.dev)
		if got != tt.want {
			t.Errorf("usbDevNodePath(%d, %d) = %q, want %q", tt.bus, tt.dev, got, tt.want)
		}
	}
}

func TestYubikeyDeviceDevices(t *testing.T) {
	dev := YubikeyDevice{
		USBDevice:     "/dev/bus/usb/003/009",
		HIDRawDevices: []string{"/dev/hidraw3", "/dev/hidraw4"},
	}
	got := dev.Devices()
	if len(got) != 3 {
		t.Fatalf("expected 3 devices, got %d", len(got))
	}
	if got[0] != "/dev/bus/usb/003/009" {
		t.Errorf("first device should be USB, got %s", got[0])
	}
}

func TestRemoveCleansUpHotplugArtifacts(t *testing.T) {
	r := newMockRunner()
	installed := map[string]bool{RulesPath(): true, VideoRulesPath(): true, ScriptPath(): true}
	if err := remove(r, func(path string) bool { return installed[path] }); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"sudo rm -f " + RulesPath(),
		"sudo rm -f " + VideoRulesPath(),
		"sudo rm -f " + ScriptPath(),
		"sudo rmdir " + ScriptDir,
		"sudo rm -rf " + StateDir,
		"sudo udevadm control --reload-rules",
	}
	if !slices.Equal(r.commands, want) {
		t.Errorf("cleanup commands = %q, want %q", r.commands, want)
	}
}

func TestDetectYubikeysIgnoresOtherUSBDevices(t *testing.T) {
	root := t.TempDir()
	sys := filepath.Join(root, "sys/bus/usb/devices")
	for path, value := range map[string]string{
		"sys/bus/usb/devices/1-1/idVendor":                                          "1050\n",
		"sys/bus/usb/devices/1-1/busnum":                                            "1\n",
		"sys/bus/usb/devices/1-1/devnum":                                            "4\n",
		"sys/bus/usb/devices/1-1/1-1:1.0/0003:1050:0406.0001/hidraw/hidraw4/uevent": "DEVNAME=hidraw4\n",
		"sys/bus/usb/devices/1-2/idVendor":                                          "046d\n",
		"sys/bus/usb/devices/1-2/busnum":                                            "1\n",
		"sys/bus/usb/devices/1-2/devnum":                                            "5\n",
		"sys/bus/usb/devices/1-2/1-2:1.0/0003:046D:C31C.0002/hidraw/hidraw5/uevent": "DEVNAME=hidraw5\n",
		"dev/bus/usb/001/004":                                                       "",
		"dev/bus/usb/001/005":                                                       "",
		"dev/hidraw4":                                                               "",
		"dev/hidraw5":                                                               "",
	} {
		path := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, key := range detectYubikeys(sys, func(path string) bool {
		_, err := os.Stat(filepath.Join(root, path))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return err == nil
	}) {
		got = append(got, key.Devices()...)
	}
	want := []string{"/dev/bus/usb/001/004", "/dev/hidraw4"}
	if !slices.Equal(got, want) {
		t.Errorf("nodes selected at startup = %q, want %q", got, want)
	}
}
