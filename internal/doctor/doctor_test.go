package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testRunner records every call, including the forms doctor must never use.
type testRunner struct {
	available  map[string]bool
	calls      [][]string
	attached   [][]string
	background [][]string
	lookups    []string
	machineOut []byte
	machineErr error
}

func (r *testRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if name == "machinectl" {
		return r.machineOut, r.machineErr
	}
	return nil, nil
}
func (r *testRunner) RunAttached(name string, args ...string) error {
	r.attached = append(r.attached, append([]string{name}, args...))
	return nil
}
func (r *testRunner) RunBackground(name string, args ...string) error {
	r.background = append(r.background, append([]string{name}, args...))
	return nil
}
func (r *testRunner) LookPath(name string) (string, error) {
	r.lookups = append(r.lookups, name)
	if r.available[name] {
		return "/usr/bin/" + name, nil
	}
	return "", fmt.Errorf("not found: %s", name)
}

// fakeInfo is a stat result a test controls: the fixture cannot create sockets.
// uid and gid stand in for the owner a root-owned fixture cannot have.
type fakeInfo struct {
	name string
	mode os.FileMode
	uid  uint32
	gid  uint32
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid, Gid: f.gid} }

// proxyAnswer is one proxy's state as the fixture's status function reports it.
type proxyAnswer struct {
	state  ProxyState
	detail string
}

// failingFile opens fine and fails on read, as an EIO after a good open.
type failingFile struct{ err error }

func (f failingFile) Read([]byte) (int, error) { return 0, f.err }
func (failingFile) Close() error               { return nil }
func (failingFile) Stat() (os.FileInfo, error) {
	return fakeInfo{name: "config.toml", mode: 0o644}, nil
}

// memoryFile is an opened descriptor whose bytes differ from the path's: the
// doctor must decode what it read, never the path again.
type memoryFile struct{ r io.Reader }

func (f memoryFile) Read(p []byte) (int, error) { return f.r.Read(p) }
func (memoryFile) Close() error                 { return nil }
func (memoryFile) Stat() (os.FileInfo, error) {
	return fakeInfo{name: "config.toml", mode: 0o644}, nil
}

// fixture builds one inert host tree: temporary directories, fake stat results
// for the sockets and a recording runner.
type fixture struct {
	t                *testing.T
	base, root       string
	home, rtdir      string
	uid              int
	machine          string
	cfgState         string // "file" (default), "absent" or "dir"
	cfgBody          string
	openErrs         map[string]error
	openData         []byte // the opened handle's bytes, when they differ from the file
	readErr          error
	rootfsState      string // "dir" (default), "absent" or "file"
	nspawn           bool
	machinectl       bool
	imageTool        bool
	waylandEnv       string
	waylandSock      bool
	defaultWayland   bool // wayland-0 exists while WAYLAND_DISPLAY is unset
	display          string
	x11Sock          bool
	x11Sockets       []string // overrides the default X0 name
	audioSock        bool
	pulseSock        bool
	noRuntime        bool
	rootfsMode       os.FileMode
	rootfsUID        uint32
	rootfsGID        uint32
	helperState      string // "files" (default), "absent" or "dir"
	helperCfgState   string // "ok" (default), "absent" or "bad"
	helperMode       os.FileMode
	helperUID        uint32
	helperModes      map[string]os.FileMode // per file: "helper" or "machine"
	helperUIDs       map[string]uint32
	missingHelpers   map[string]bool
	helperCfgUID     uint32
	helperCfgMode    os.FileMode
	helperCfgFileUID uint32
	helperMachine    string
	helperRootfs     string
	ruleState        string
	polkitState      string
	udevYubi         string
	udevVideo        string
	broker           bool
	notify           bool
	screencast       bool
	proxy            map[string]proxyAnswer
	proxyCalls       []string
	machineErr       error
	deny             map[string]error
	overrides        map[string]os.FileInfo
	runner           *testRunner
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(body), mode))
}
func mkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		must(t, os.MkdirAll(dir, 0o755))
	}
}
func swap[T any](t *testing.T, target *T, value T) {
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}
func newFixture(t *testing.T) *fixture {
	base := t.TempDir()
	f := &fixture{
		t: t, base: base, root: filepath.Join(base, "data", "intuneme"),
		home: filepath.Join(base, "home"), rtdir: filepath.Join(base, "run"),
		uid: os.Getuid(), machine: "docmachine",
		rootfsMode: 0o755, helperMode: 0o755,
		ruleState: "present", polkitState: "present", udevYubi: "present", udevVideo: "present",
		nspawn: true, machinectl: true, imageTool: true,
		waylandEnv: "wayland-0", waylandSock: true, audioSock: true,
		openErrs: make(map[string]error), overrides: make(map[string]os.FileInfo),
		proxy: make(map[string]proxyAnswer), deny: make(map[string]error),
		helperModes: make(map[string]os.FileMode), helperUIDs: make(map[string]uint32),
		missingHelpers: make(map[string]bool),
		runner:         &testRunner{available: map[string]bool{}, machineOut: []byte("Name=docmachine\n")},
	}
	f.helperMachine, f.helperRootfs, f.helperCfgUID = f.machine, f.rootfsPath(), uint32(f.uid)
	return f
}
func (f *fixture) rootfsPath() string { return filepath.Join(f.root, "rootfs") }
func (f *fixture) configPath() string { return filepath.Join(f.root, "config.toml") }
func (f *fixture) x11Dir() string     { return filepath.Join(f.base, "x11") }
func (f *fixture) paths() map[string]string {
	p := filepath.Join(f.base, "paths")
	libexec := filepath.Join(p, "libexec")
	return map[string]string{
		"helper": filepath.Join(libexec, "nsenter-exec"), "machine": filepath.Join(libexec, "machine-exec"),
		"helperCfg": filepath.Join(libexec, "nsenter-exec.toml"), "rule": filepath.Join(p, "sudoers"),
		"polkit": filepath.Join(p, "polkit"), "yubi": filepath.Join(p, "udev-yubikey"),
		"video": filepath.Join(p, "udev-video"), "x11": f.x11Dir(),
	}
}

// apply creates the tree, replaces the package seams and returns the options.
func (f *fixture) apply() Options {
	p := f.paths()
	mkdir(f.t, f.root, f.home, f.rtdir, filepath.Dir(p["helper"]), f.x11Dir())
	switch f.rootfsState {
	case "absent":
	case "file":
		write(f.t, f.rootfsPath(), "not a directory", 0o644)
	default:
		mkdir(f.t, f.rootfsPath())
	}
	if f.rootfsState != "absent" {
		mode := os.ModeDir | f.rootfsMode
		if f.rootfsState == "file" {
			mode = f.rootfsMode
		}
		// The evaluator stats the resolved path, so the override uses it too.
		resolved, err := filepath.EvalSymlinks(f.rootfsPath())
		must(f.t, err)
		f.overrides[resolved] = fakeInfo{name: "rootfs", mode: mode, uid: f.rootfsUID, gid: f.rootfsGID}
	}
	switch f.cfgState {
	case "dir":
		mkdir(f.t, f.configPath())
	case "absent":
	default:
		body := f.cfgBody
		if body == "" {
			body = fmt.Sprintf("machine_name = %q\nrootfs_path = %q\nhost_uid = %d\nhost_user = %q\nbroker_proxy = %t\nnotify_proxy = %t\nscreencast_proxy = %t\n",
				f.machine, f.rootfsPath(), f.uid, "tester", f.broker, f.notify, f.screencast)
		}
		write(f.t, f.configPath(), body, 0o644)
	}
	for _, key := range []string{"helper", "machine"} {
		if f.helperState == "absent" || f.missingHelpers[key] {
			continue
		}
		if f.helperState == "dir" {
			f.overrides[p[key]] = fakeInfo{name: key, mode: os.ModeDir | 0o755}
			continue
		}
		write(f.t, p[key], "helper", 0o755)
		mode, uid := f.helperMode, f.helperUID
		if m, ok := f.helperModes[key]; ok {
			mode = m
		}
		if u, ok := f.helperUIDs[key]; ok {
			uid = u
		}
		f.overrides[p[key]] = fakeInfo{name: key, mode: mode, uid: uid}
	}
	if f.helperCfgState != "absent" {
		body := fmt.Sprintf("machine = %q\nuser = %q\nuid = %d\ngid = %d\nhome = %q\nrootfs = %q\n",
			f.helperMachine, "tester", f.helperCfgUID, f.helperCfgUID, "/home/tester", f.helperRootfs)
		if f.helperCfgState == "bad" {
			body = "not toml {{{\n"
		}
		write(f.t, p["helperCfg"], body, 0o644)
		cfgMode, cfgUID := os.FileMode(0o644), f.helperCfgFileUID
		if f.helperCfgMode != 0 {
			cfgMode = f.helperCfgMode
		}
		f.overrides[p["helperCfg"]] = fakeInfo{name: "nsenter-exec.toml", mode: cfgMode, uid: cfgUID}
	}
	for key, state := range map[string]string{"rule": f.ruleState, "polkit": f.polkitState, "yubi": f.udevYubi, "video": f.udevVideo} {
		switch state {
		case "present":
			write(f.t, p[key], key, 0o644)
		case "dir":
			mkdir(f.t, p[key])
		case "eacces":
			f.deny[p[key]] = syscall.EACCES
		}
	}
	swap(f.t, &helperPath, p["helper"])
	swap(f.t, &machineHelperPath, p["machine"])
	swap(f.t, &helperConfigPath, p["helperCfg"])
	swap(f.t, &sudoersRulePath, p["rule"])
	swap(f.t, &polkitRulePath, p["polkit"])
	swap(f.t, &x11SocketDir, f.x11Dir())
	swap(f.t, &udevRulesPath, func() string { return p["yubi"] })
	swap(f.t, &udevVideoRulesPath, func() string { return p["video"] })
	// The checks only read the stat mode, so a socket is a mode bit here.
	sock := func(path string) { f.overrides[path] = fakeInfo{name: filepath.Base(path), mode: os.ModeSocket} }
	if f.waylandSock && f.waylandEnv != "" {
		sock(filepath.Join(f.rtdir, f.waylandEnv))
	}
	if f.defaultWayland {
		sock(filepath.Join(f.rtdir, "wayland-0"))
	}
	x11Sockets := f.x11Sockets
	if len(x11Sockets) == 0 && f.x11Sock {
		x11Sockets = []string{"X0"}
	}
	for _, name := range x11Sockets {
		sock(filepath.Join(f.x11Dir(), name))
	}
	if f.audioSock {
		sock(filepath.Join(f.rtdir, "pipewire-0"))
	}
	if f.pulseSock {
		sock(filepath.Join(f.rtdir, "pulse", "native"))
	}
	f.t.Setenv("HOME", f.home)
	f.t.Setenv("WAYLAND_DISPLAY", f.waylandEnv)
	f.t.Setenv("DISPLAY", f.display)
	runtimeDir := f.rtdir
	if f.noRuntime {
		runtimeDir = ""
	}
	f.t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	f.runner.available["systemd-nspawn"] = f.nspawn
	f.runner.available["machinectl"] = f.machinectl
	f.runner.available["podman"] = f.imageTool
	f.runner.machineErr = f.machineErr
	return Options{
		Root: f.root, Runner: f.runner,
		Stat: func(path string) (os.FileInfo, error) {
			if err, ok := f.deny[path]; ok {
				return nil, err
			}
			if info, ok := f.overrides[path]; ok {
				return info, nil
			}
			return os.Stat(path)
		},
		Open: func(path string) (File, error) {
			if err, ok := f.openErrs[path]; ok {
				return nil, err
			}
			if f.openData != nil && path == f.configPath() {
				return memoryFile{r: bytes.NewReader(f.openData)}, nil
			}
			if f.readErr != nil && path == f.configPath() {
				return failingFile{err: f.readErr}, nil
			}
			return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		},
		ProxyStatus: func(name string) (ProxyState, string) {
			f.proxyCalls = append(f.proxyCalls, name)
			if answer, ok := f.proxy[name]; ok {
				return answer.state, answer.detail
			}
			return ProxyRunning, "running"
		},
	}
}
func (f *fixture) run() Report { return Run(f.apply()) }
func checkByID(t *testing.T, report Report, id string) Check {
	t.Helper()
	for _, c := range report.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("report has no check %q: %+v", id, report.Checks)
	return Check{}
}
func assertCheck(t *testing.T, c Check, want Status, wantText, wantFix string) {
	t.Helper()
	if c.Status != want {
		t.Fatalf("%s status = %s, want %s (message %q)", c.ID, c.Status, want, c.Message)
	}
	if c.Status != Pass && c.Fix == "" {
		t.Errorf("%s is %s without a fix", c.ID, c.Status)
	}
	if wantText != "" && !strings.Contains(c.Message, wantText) {
		t.Errorf("%s message %q does not contain %q", c.ID, c.Message, wantText)
	}
	if wantFix != "" && !strings.Contains(c.Fix, wantFix) {
		t.Errorf("%s fix %q does not contain %q", c.ID, c.Fix, wantFix)
	}
}

func TestDoctorHostChecks(t *testing.T) {
	tests := []struct {
		name              string
		id                string
		mutate            func(*fixture)
		want              Status
		wantText, wantFix string
	}{
		{name: "nspawn pass", id: "host.nspawn", want: Pass, wantText: "systemd-nspawn"},
		{name: "systemd-nspawn missing alone", id: "host.nspawn", mutate: func(f *fixture) { f.nspawn = false }, want: Fail, wantText: "systemd-nspawn", wantFix: "systemd-container"},
		{name: "machinectl missing alone", id: "host.nspawn", mutate: func(f *fixture) { f.machinectl = false }, want: Fail, wantText: "machinectl", wantFix: "systemd-container"},
		{name: "image tool pass", id: "host.image-tool", want: Pass, wantText: "podman"},
		{name: "image tool missing after init", id: "host.image-tool", mutate: func(f *fixture) { f.imageTool = false }, want: Warn, wantText: "recreate", wantFix: "podman"},
		{name: "image tool missing before init", id: "host.image-tool", mutate: func(f *fixture) { f.cfgState, f.imageTool = "absent", false }, want: Fail, wantText: "cannot pull", wantFix: "podman"},
		{name: "display pass", id: "host.display", want: Pass, wantText: "Wayland"},
		{name: "display headless", id: "host.display", mutate: func(f *fixture) { f.waylandSock, f.waylandEnv = false, "" }, want: Fail, wantText: "graphical session", wantFix: "graphical session"},
		{name: "audio pass", id: "host.audio", want: Pass, wantText: "pipewire-0"},
		{name: "pulseaudio only passes", id: "host.audio", mutate: func(f *fixture) { f.audioSock, f.pulseSock = false, true }, want: Pass, wantText: "pulse/native"},
		{name: "audio missing", id: "host.audio", mutate: func(f *fixture) { f.audioSock = false }, want: Warn, wantText: "PipeWire", wantFix: "PipeWire"},
		{name: "audio without runtime dir", id: "host.audio", mutate: func(f *fixture) { f.noRuntime = true }, want: Warn, wantText: "XDG_RUNTIME_DIR"},
		{name: "config pass", id: "host.config", want: Pass, wantText: "is valid"},
		{name: "config absent", id: "host.config", mutate: func(f *fixture) { f.cfgState = "absent" }, want: Warn, wantText: "not initialized", wantFix: "intuneme init"},
		{name: "rootfs pass", id: "host.rootfs", want: Pass, wantText: "0:0"},
		{name: "rootfs is a file", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsState = "file" }, want: Warn, wantText: "not a directory", wantFix: "intuneme start"},
		{name: "rootfs owned by a non-root uid with gid 0", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsUID = uint32(f.uid) + 1000 }, want: Warn, wantText: fmt.Sprintf("%d:0", os.Getuid()+1000), wantFix: "intuneme start"},
		{name: "rootfs wrong GID", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsGID = 100 }, want: Warn, wantText: "100", wantFix: "intuneme start"},
		{name: "rootfs mode 0775", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsMode = 0o775 }, want: Warn, wantText: "0775", wantFix: "intuneme start"},
		{name: "rootfs mode 02755", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsMode = os.ModeSetgid | 0o755 }, want: Warn, wantText: "02755", wantFix: "intuneme start"},
		{name: "rootfs mode 01755", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsMode = os.ModeSticky | 0o755 }, want: Warn, wantText: "01755", wantFix: "intuneme start"},
		{name: "rootfs mode 04755", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsMode = os.ModeSetuid | 0o755 }, want: Warn, wantText: "04755", wantFix: "intuneme start"},
		{name: "helpers pass", id: "host.helpers", want: Pass, wantText: "sudoers rule"},
		{name: "helpers missing", id: "host.helpers", mutate: func(f *fixture) { f.helperState = "absent" }, want: Fail, wantText: "cannot stat", wantFix: "intuneme start"},
		{name: "polkit pass", id: "host.polkit", want: Pass, wantText: "is installed"},
		{name: "polkit absent", id: "host.polkit", mutate: func(f *fixture) { f.polkitState = "absent" }, want: Fail, wantText: "is missing", wantFix: "intuneme start"},
		{name: "polkit unreadable", id: "host.polkit", mutate: func(f *fixture) { f.polkitState = "eacces" }, want: Skip, wantText: "could not be read"},
		{name: "container pass", id: "host.container", want: Pass, wantText: "is running"},
		{name: "container unknown", id: "host.container", mutate: func(f *fixture) {
			f.runner.machineOut, f.machineErr = []byte("Could not get path to machine: No machine 'docmachine' known\n"), errors.New("exit status 1")
		}, want: Warn, wantText: "not running", wantFix: "intuneme start"},
		{name: "proxies pass", id: "host.proxies", mutate: func(f *fixture) { f.broker = true }, want: Pass, wantText: "broker"},
		{name: "proxies none enabled", id: "host.proxies", want: Skip, wantText: "no proxy"},
		{name: "udev pass", id: "host.udev", want: Pass, wantText: "udev rules"},
		{name: "udev video rule missing", id: "host.udev", mutate: func(f *fixture) { f.udevVideo = "absent" }, want: Warn, wantText: "not installed", wantFix: "intuneme udev install"},
		{name: "udev YubiKey rule missing", id: "host.udev", mutate: func(f *fixture) { f.udevYubi = "absent" }, want: Warn, wantText: "not installed", wantFix: "intuneme udev install"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			assertCheck(t, checkByID(t, f.run(), tt.id), tt.want, tt.wantText, tt.wantFix)
		})
	}
}

func TestDoctorDisplayIsReal(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fixture)
		want   Status
	}{
		{name: "headless", mutate: func(f *fixture) { f.waylandEnv, f.waylandSock = "", false }, want: Fail},
		{name: "environment without sockets", mutate: func(f *fixture) { f.waylandSock, f.display = false, ":0" }, want: Fail},
		{name: "WAYLAND_DISPLAY without a socket", mutate: func(f *fixture) { f.waylandSock = false }, want: Fail},
		{name: "DISPLAY without an X socket", mutate: func(f *fixture) { f.waylandEnv, f.waylandSock, f.display = "", false, ":0" }, want: Fail},
		{name: "remote DISPLAY with a local X socket", mutate: func(f *fixture) {
			f.waylandEnv, f.waylandSock, f.display, f.x11Sock = "", false, "otherhost:0", true
		}, want: Fail},
		{name: "wayland socket", want: Pass},
		{name: "X socket for a local DISPLAY", mutate: func(f *fixture) { f.waylandEnv, f.waylandSock, f.display, f.x11Sock = "", false, ":0", true }, want: Pass},
		{name: "both variables unset with X0 and wayland-0 present", mutate: func(f *fixture) {
			f.waylandEnv, f.waylandSock, f.defaultWayland, f.display, f.x11Sock = "", false, true, "", true
		}, want: Fail},
		{name: "DISPLAY :1 with only X0", mutate: func(f *fixture) {
			f.waylandEnv, f.waylandSock, f.display, f.x11Sock = "", false, ":1", true
		}, want: Fail},
		{name: "DISPLAY :1 with its own X1", mutate: func(f *fixture) {
			f.waylandEnv, f.waylandSock, f.display, f.x11Sockets = "", false, ":1", []string{"X1"}
		}, want: Pass},
		{name: "WAYLAND_DISPLAY wayland-1 with only wayland-0", mutate: func(f *fixture) {
			f.waylandEnv, f.waylandSock, f.defaultWayland = "wayland-1", false, true
		}, want: Fail},
		{name: "WAYLAND_DISPLAY wayland-1 with wayland-1", mutate: func(f *fixture) {
			f.waylandEnv = "wayland-1"
		}, want: Pass},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			if c := checkByID(t, f.run(), "host.display"); c.Status != tt.want {
				t.Fatalf("status = %s, want %s (%q)", c.Status, tt.want, c.Message)
			}
		})
	}
}

func TestDoctorConfigStates(t *testing.T) {
	tests := []struct {
		name              string
		mutate            func(*fixture)
		want              Status
		wantText, wantFix string
		wantLeftover      bool
		noLeftover        bool
		wantHandleRootfs  bool
	}{
		{name: "a leftover rootfs warns and names it", mutate: func(f *fixture) { f.cfgState = "absent" }, want: Warn, wantText: "leftover rootfs", wantFix: "intuneme init", wantLeftover: true},
		{name: "no config and no rootfs is not initialized", mutate: func(f *fixture) { f.cfgState, f.rootfsState = "absent", "absent" }, want: Warn, wantText: "not initialized", wantFix: "intuneme init", noLeftover: true},
		{name: "an unreadable config fails with the open error", mutate: func(f *fixture) {
			f.openErrs[f.configPath()] = syscall.EACCES
		}, want: Fail, wantText: "permission denied"},
		{name: "a config that is a directory fails", mutate: func(f *fixture) { f.cfgState = "dir" }, want: Fail, wantText: "not a regular file"},
		{name: "a config that does not decode fails with the decode error", mutate: func(f *fixture) { f.cfgBody = "not toml {{{\n" }, want: Fail, wantText: "toml:"},
		{name: "a config that fails validation names the validation error", mutate: func(f *fixture) {
			f.cfgBody = "rootfs_path = \"/\"\n"
		}, want: Fail, wantText: "must not be the filesystem root"},
		{name: "a valid config whose read fails keeps it and never passes", mutate: func(f *fixture) {
			f.readErr = errors.New("read failed")
		}, want: Fail, wantText: "read failed"},
		{name: "a valid config without a rootfs warns", mutate: func(f *fixture) { f.rootfsState = "absent" }, want: Warn, wantText: "missing", wantFix: "intuneme init"},
		{name: "the opened handle's bytes are decoded, not the path", mutate: func(f *fixture) {
			// The file on disk would fail validation; the handle read names an
			// existing rootfs, so a decode of the handle passes and a second
			// load by path cannot.
			other := filepath.Join(f.base, "other", "rootfs")
			mkdir(f.t, other)
			f.cfgBody = "rootfs_path = \"/\"\n"
			f.openData = []byte(fmt.Sprintf("machine_name = %q\nrootfs_path = %q\nhost_uid = %d\nhost_user = %q\n",
				f.machine, other, f.uid, "tester"))
		}, want: Pass, wantHandleRootfs: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.mutate(f)
			report := f.run()
			c := checkByID(t, report, "host.config")
			assertCheck(t, c, tt.want, tt.wantText, tt.wantFix)
			if tt.wantLeftover && !strings.Contains(c.Message, f.rootfsPath()) {
				t.Errorf("message %q does not name the leftover rootfs %s", c.Message, f.rootfsPath())
			}
			if tt.noLeftover && strings.Contains(c.Message, "leftover rootfs") {
				t.Errorf("message %q names a leftover rootfs when none exists", c.Message)
			}
			if tt.wantHandleRootfs {
				other := filepath.Join(f.base, "other", "rootfs")
				if c.Status != Pass || !strings.Contains(c.Message, other) {
					t.Errorf("host.config = %s (%q), want pass naming the handle's rootfs %s", c.Status, c.Message, other)
				}
				if strings.Contains(c.Message, f.rootfsPath()) {
					t.Errorf("message %q reads the path's rootfs, not the handle's", c.Message)
				}
			}
			if tt.name == "a valid config whose read fails keeps it and never passes" {
				// A second read by path would succeed, since the file is valid
				// and the default rootfs exists: only the injected read error
				// may make this check fail.
				body, err := os.ReadFile(f.configPath())
				must(t, err)
				if !strings.Contains(string(body), f.rootfsPath()) {
					t.Fatalf("config.toml does not name the rootfs: %q", body)
				}
				if info, err := os.Stat(f.rootfsPath()); err != nil || !info.IsDir() {
					t.Fatalf("default rootfs %s is not a directory: %v", f.rootfsPath(), err)
				}
			}
		})
	}
}

func TestDoctorHelpersStates(t *testing.T) {
	tests := []struct {
		name                        string
		mutate                      func(*fixture)
		want                        Status
		wantText, wantFix, alsoText string
		mismatchFixExact            bool
		fixExact                    string // the fix, compared by equality
	}{
		{name: "an unreadable rule alone is skipped", mutate: func(f *fixture) { f.ruleState, f.broker = "eacces", true }, want: Skip, wantText: "could not be checked by this user"},
		{name: "absent rule fails", mutate: func(f *fixture) { f.ruleState = "absent" }, want: Fail, wantText: "missing"},
		{name: "rule is a directory", mutate: func(f *fixture) { f.ruleState = "dir" }, want: Fail, wantText: "not a regular file"},
		{name: "helper is a directory", mutate: func(f *fixture) { f.helperState = "dir" }, want: Fail, wantText: "not a regular file"},
		{name: "missing helper config fails", mutate: func(f *fixture) { f.helperCfgState = "absent" }, want: Fail, wantText: "cannot stat"},
		{name: "helper config does not parse", mutate: func(f *fixture) { f.helperCfgState = "bad" }, want: Fail, wantText: "does not load"},
		{name: "nsenter helper missing alone", mutate: func(f *fixture) { f.missingHelpers["helper"] = true }, want: Fail, wantText: "nsenter-exec"},
		{name: "machine helper missing alone", mutate: func(f *fixture) { f.missingHelpers["machine"] = true }, want: Fail, wantText: "machine-exec"},
		{name: "nsenter helper owned by a non-root uid with gid 0", mutate: func(f *fixture) { f.helperUIDs["helper"] = uint32(f.uid) + 1000 }, want: Fail, wantText: "not root"},
		{name: "machine helper owned by a non-root uid with gid 0", mutate: func(f *fixture) { f.helperUIDs["machine"] = uint32(f.uid) + 1000 }, want: Fail, wantText: "not root"},
		{name: "nsenter helper group-writable", mutate: func(f *fixture) { f.helperModes["helper"] = 0o775 }, want: Fail, wantText: "group- or world-writable"},
		{name: "machine helper group-writable", mutate: func(f *fixture) { f.helperModes["machine"] = 0o775 }, want: Fail, wantText: "group- or world-writable"},
		{name: "nsenter helper world-writable", mutate: func(f *fixture) { f.helperModes["helper"] = 0o757 }, want: Fail, wantText: "group- or world-writable"},
		{name: "machine helper world-writable", mutate: func(f *fixture) { f.helperModes["machine"] = 0o757 }, want: Fail, wantText: "group- or world-writable"},
		{name: "helper config owned by a non-root uid with gid 0", mutate: func(f *fixture) { f.helperCfgFileUID = uint32(f.uid) + 1000 }, want: Fail, wantText: "not root"},
		{name: "helper config group-writable", mutate: func(f *fixture) { f.helperCfgMode = 0o664 }, want: Fail, wantText: "group- or world-writable"},
		{name: "helper config world-writable", mutate: func(f *fixture) { f.helperCfgMode = 0o646 }, want: Fail, wantText: "group- or world-writable"},
		{name: "helper not owned by root fails", mutate: func(f *fixture) { f.helperUID = uint32(f.uid) + 1000 }, want: Fail, wantText: "not root"},
		{name: "group-writable helper fails", mutate: func(f *fixture) { f.helperMode = 0o775 }, want: Fail, wantText: "group- or world-writable"},
		{name: "world-writable helper fails", mutate: func(f *fixture) { f.helperMode = 0o757 }, want: Fail, wantText: "group- or world-writable"},
		{name: "another machine warns and names it", mutate: func(f *fixture) { f.helperMachine = "othermachine" }, want: Warn, wantText: "othermachine", mismatchFixExact: true},
		{name: "another rootfs warns and names it", mutate: func(f *fixture) { f.helperRootfs = filepath.Join(f.base, "other", "rootfs") }, want: Warn, mismatchFixExact: true},
		{name: "another UID warns and names it", mutate: func(f *fixture) { f.helperCfgUID = uint32(f.uid) + 1 }, want: Warn, mismatchFixExact: true},
		{name: "a mismatched config with an unreadable rule warns and names both", mutate: func(f *fixture) { f.helperMachine, f.ruleState = "othermachine", "eacces" }, want: Warn, wantText: "othermachine", alsoText: "could not be checked by this user", mismatchFixExact: true},
		{name: "a missing helper with an unreadable rule fails and names both", mutate: func(f *fixture) {
			f.missingHelpers["machine"], f.ruleState = true, "eacces"
		}, want: Fail, wantText: "machine-exec", alsoText: "could not be checked by this user", fixExact: "intuneme start"},
		{name: "an absent rule never hides another root's config", mutate: func(f *fixture) {
			f.helperMachine, f.ruleState = "othermachine", "absent"
		}, want: Fail, wantText: "sudoers rule", alsoText: "othermachine"},
		{name: "a missing machine helper never hides a mismatched config", mutate: func(f *fixture) {
			f.missingHelpers["machine"], f.helperMachine = true, "othermachine"
		}, want: Fail, wantText: "machine-exec", alsoText: "othermachine"},
		{name: "a missing nsenter helper never hides a config parse error", mutate: func(f *fixture) {
			f.missingHelpers["helper"], f.helperCfgState = true, "bad"
		}, want: Fail, wantText: "does not load", alsoText: "nsenter-exec"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.mutate(f)
			report := f.run()
			c := checkByID(t, report, "host.helpers")
			assertCheck(t, c, tt.want, tt.wantText, tt.wantFix)
			if tt.alsoText != "" && !strings.Contains(c.Message, tt.alsoText) {
				t.Errorf("message %q does not also name %q", c.Message, tt.alsoText)
			}
			if tt.mismatchFixExact {
				if got, want := c.Fix, "intuneme start --root "+f.root; got != want {
					t.Fatalf("fix = %q, want exactly %q", got, want)
				}
			}
			if tt.fixExact != "" && c.Fix != tt.fixExact {
				t.Fatalf("fix = %q, want exactly %q", c.Fix, tt.fixExact)
			}
			if tt.name == "an unreadable rule alone is skipped" {
				wantFix := manualRuleFix(sudoersRulePath)
				if c.Fix != wantFix {
					t.Fatalf("fix = %q, want exactly %q", c.Fix, wantFix)
				}
				if !strings.Contains(c.Message, sudoersRulePath) {
					t.Errorf("message %q does not name the unchecked rule %s", c.Message, sudoersRulePath)
				}
				raw, err := json.Marshal(c)
				must(t, err)
				var fields map[string]json.RawMessage
				must(t, json.Unmarshal(raw, &fields))
				if got := strings.Join(sortedKeys(fields), ","); got != "fix,id,message,status" {
					t.Errorf("keys = %q, want exactly id, status, message and fix", got)
				}
				// host.helpers is the only skip here: the fixture runs a proxy.
				if report.Summary.Skip != 1 {
					t.Fatalf("summary skip = %d, want the skip counted exactly once", report.Summary.Skip)
				}
			}
			if tt.name == "another rootfs warns and names it" && !strings.Contains(c.Message, f.helperRootfs) {
				t.Errorf("message %q does not name %q", c.Message, f.helperRootfs)
			}
			if tt.name == "another UID warns and names it" && !strings.Contains(c.Message, fmt.Sprintf("uid %d", f.uid+1)) {
				t.Errorf("message %q does not name the other uid", c.Message)
			}
		})
	}
}

// manualRuleFix is the expected fix text, written out here rather than taken
// from the package, so the test is an independent oracle for it.
func manualRuleFix(path string) string {
	return "verify by hand: sudo test -f " + path + " (shows the file exists; not that sudo or polkit loads it)"
}

func TestDoctorPolkitUnreadable(t *testing.T) {
	f := newFixture(t)
	f.polkitState = "eacces"
	report := f.run()
	c := checkByID(t, report, "host.polkit")
	if c.Status != Skip {
		t.Fatalf("host.polkit status = %s, want skip (%q)", c.Status, c.Message)
	}
	if want := manualRuleFix(polkitRulePath); c.Fix != want {
		t.Fatalf("fix = %q, want exactly the labeled manual check %q", c.Fix, want)
	}
	if !strings.Contains(c.Message, polkitRulePath) {
		t.Errorf("message %q does not name the polkit rule", c.Message)
	}
	// The fix is output only: doctor starts nothing and calls no sudo.
	for _, call := range f.runner.calls {
		if call[0] == "sudo" || (call[0] == "intuneme" && len(call) > 1 && call[1] == "start") {
			t.Errorf("doctor ran %v", call)
		}
	}
	for _, name := range f.runner.lookups {
		if name == "sudo" {
			t.Errorf("doctor looked up sudo")
		}
	}
	if len(f.runner.attached) != 0 || len(f.runner.background) != 0 {
		t.Errorf("doctor ran an attached or background command: %v %v", f.runner.attached, f.runner.background)
	}
}

func TestDoctorUnreadableRulesOnAStandardHost(t *testing.T) {
	f := newFixture(t)
	// Debian and Ubuntu close both rule directories to normal users.
	f.ruleState, f.polkitState = "eacces", "eacces"
	f.broker, f.notify, f.screencast = true, true, true
	report := f.run()
	for _, c := range report.Checks {
		switch c.ID {
		case "host.helpers":
			if c.Status != Skip {
				t.Errorf("host.helpers = %s, want skip (%q)", c.Status, c.Message)
			}
			if want := manualRuleFix(sudoersRulePath); c.Fix != want {
				t.Errorf("host.helpers fix = %q, want %q", c.Fix, want)
			}
		case "host.polkit":
			if c.Status != Skip {
				t.Errorf("host.polkit = %s, want skip (%q)", c.Status, c.Message)
			}
			if want := manualRuleFix(polkitRulePath); c.Fix != want {
				t.Errorf("host.polkit fix = %q, want %q", c.Fix, want)
			}
		default:
			if c.Status != Pass {
				t.Errorf("%s = %s on a fully initialized host, want pass (%q)", c.ID, c.Status, c.Message)
			}
		}
		if c.Fix == "intuneme start" {
			t.Errorf("%s has the fix \"intuneme start\", which cannot change a directory's permissions", c.ID)
		}
	}
	if want := (Summary{Pass: 9, Skip: 2}); report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}
}

func TestDoctorMachineQueryError(t *testing.T) {
	tests := []struct {
		name               string
		broker             bool
		out                []byte
		wantText, wantSkip string
	}{
		{name: "unknown machine is a stopped container", broker: true, out: []byte("Could not get path to machine: No machine 'docmachine' known\n"), wantText: "not running", wantSkip: "not running"},
		{name: "a failed query keeps its error", broker: true, wantText: "D-Bus connection failed", wantSkip: "D-Bus connection failed"},
		{name: "unknown machine with no proxies enabled", out: []byte("Could not get path to machine: No machine 'docmachine' known\n"), wantText: "not running", wantSkip: "not running"},
		{name: "a failed query with no proxies enabled", wantText: "D-Bus connection failed", wantSkip: "D-Bus connection failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.broker = tt.broker
			f.runner.machineOut = tt.out
			if tt.wantText == "not running" {
				f.machineErr = errors.New("exit status 1")
			} else {
				f.machineErr = errors.New("machinectl: D-Bus connection failed")
			}
			report := f.run()
			c := checkByID(t, report, "host.container")
			assertCheck(t, c, Warn, tt.wantText, "intuneme start")
			if tt.wantText != "not running" && strings.Contains(c.Message, "not running") {
				t.Fatalf("message %q reports a failed query as not running", c.Message)
			}
			for _, id := range []string{"host.proxies", "host.udev"} {
				got := checkByID(t, report, id)
				if got.Status != Skip || !strings.Contains(got.Message, tt.wantSkip) {
					t.Fatalf("%s = %+v, want a skip naming %q", id, got, tt.wantSkip)
				}
				if got.Fix == "" {
					t.Errorf("%s is skip without a fix", id)
				}
			}
			if len(f.proxyCalls) != 0 {
				t.Errorf("asked about %v while the machine query failed", f.proxyCalls)
			}
			// Every check that did not pass names a fix, the skipped ones included.
			for _, got := range report.Checks {
				if got.Status != Pass && got.Fix == "" {
					t.Errorf("%s is %s without a fix", got.ID, got.Status)
				}
			}
		})
	}
}

func TestDoctorAsksOnlyEnabledProxies(t *testing.T) {
	tests := []struct {
		name              string
		mutate            func(*fixture)
		want              Status
		wantText, wantFix string
		wantFixExact      string
		wantCalls         string
	}{
		{name: "notification only", mutate: func(f *fixture) { f.notify = true }, want: Pass, wantCalls: ProxyNotify},
		{name: "screencast only", mutate: func(f *fixture) { f.screencast = true }, want: Pass, wantCalls: ProxyScreencast},
		{name: "the broker is never asked when disabled", mutate: func(f *fixture) {
			f.notify = true
			f.proxy[ProxyBroker] = proxyAnswer{state: ProxyStopped}
		}, want: Pass, wantCalls: ProxyNotify},
		{name: "a stopped proxy warns with stop then start", mutate: func(f *fixture) {
			f.broker = true
			f.proxy[ProxyBroker] = proxyAnswer{state: ProxyStopped, detail: "PID file is stale"}
		}, want: Warn, wantText: "not running", wantFixExact: "intuneme stop, then intuneme start", wantCalls: ProxyBroker},
		{name: "an unknown proxy warns", mutate: func(f *fixture) {
			f.broker = true
			f.proxy[ProxyBroker] = proxyAnswer{state: ProxyUnknown, detail: "no session bus"}
		}, want: Warn, wantText: "unknown", wantCalls: ProxyBroker},
		{name: "no proxy enabled asks nothing", want: Skip, wantText: "no proxy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			c := checkByID(t, f.run(), "host.proxies")
			assertCheck(t, c, tt.want, tt.wantText, tt.wantFix)
			if tt.wantFixExact != "" && c.Fix != tt.wantFixExact {
				t.Fatalf("fix = %q, want exactly %q", c.Fix, tt.wantFixExact)
			}
			if got := strings.Join(f.proxyCalls, ","); got != tt.wantCalls {
				t.Fatalf("asked about %q, want %q", got, tt.wantCalls)
			}
		})
	}
}

func TestDoctorBeforeInit(t *testing.T) {
	f := newFixture(t)
	f.cfgState, f.rootfsState = "absent", "absent"
	report := f.run()
	wantIDs := []string{
		"host.nspawn", "host.image-tool", "host.display", "host.audio", "host.config", "host.rootfs",
		"host.helpers", "host.polkit", "host.container", "host.proxies", "host.udev",
	}
	if len(report.Checks) != len(wantIDs) {
		t.Fatalf("got %d checks, want %d", len(report.Checks), len(wantIDs))
	}
	for i, id := range wantIDs {
		if report.Checks[i].ID != id {
			t.Fatalf("check %d is %s, want %s", i, report.Checks[i].ID, id)
		}
	}
	for _, c := range report.Checks[:4] {
		if c.Status == Skip {
			t.Errorf("%s is skip before init; want it to run", c.ID)
		}
	}
	if got := checkByID(t, report, "host.config"); got.Status != Warn {
		t.Errorf("host.config status = %s, want warn", got.Status)
	}
	for _, c := range report.Checks[5:] {
		if c.Status != Skip {
			t.Errorf("%s status = %s, want skip", c.ID, c.Status)
		}
		if !strings.Contains(c.Message, "host.config") {
			t.Errorf("%s skip message %q does not name host.config", c.ID, c.Message)
		}
	}
	// Every check that did not pass names a fix, each skip included.
	for _, c := range report.Checks {
		if c.Status != Pass && c.Fix == "" {
			t.Errorf("%s is %s without a fix", c.ID, c.Status)
		}
	}
}

func TestDoctorImageToolNeedsInit(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fixture)
		want   Status
	}{
		{name: "no config fails", mutate: func(f *fixture) { f.cfgState, f.imageTool = "absent", false }, want: Fail},
		{name: "unreadable config fails", mutate: func(f *fixture) {
			f.openErrs[f.configPath()] = syscall.EACCES
			f.imageTool = false
		}, want: Fail},
		{name: "config without a rootfs fails", mutate: func(f *fixture) { f.rootfsState, f.imageTool = "absent", false }, want: Fail},
		{name: "initialized host warns", mutate: func(f *fixture) { f.imageTool = false }, want: Warn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.mutate(f)
			assertCheck(t, checkByID(t, f.run(), "host.image-tool"), tt.want, "", "podman")
		})
	}
}

func TestDoctorReportJSON(t *testing.T) {
	f := newFixture(t)
	f.waylandSock, f.waylandEnv = false, "" // host.display fails
	f.audioSock = false                     // host.audio warns
	f.broker = true
	f.proxy[ProxyBroker] = proxyAnswer{state: ProxyUnknown, detail: "no session bus"}
	f.polkitState = "eacces" // host.polkit skips
	report := f.run()
	raw, err := json.Marshal(report)
	must(t, err)
	var top map[string]json.RawMessage
	must(t, json.Unmarshal(raw, &top))
	if got := strings.Join(sortedKeys(top), ","); got != "checks,summary" {
		t.Fatalf("report keys = %v, want exactly checks and summary", sortedKeys(top))
	}
	// The order oracle is written out here, never read from the package.
	wantIDs := []string{
		"host.nspawn", "host.image-tool", "host.display", "host.audio", "host.config", "host.rootfs",
		"host.helpers", "host.polkit", "host.container", "host.proxies", "host.udev",
	}
	var checks []json.RawMessage
	must(t, json.Unmarshal(top["checks"], &checks))
	if len(checks) != len(wantIDs) {
		t.Fatalf("got %d checks, want %d", len(checks), len(wantIDs))
	}
	counts := make(map[Status]int)
	for i, id := range wantIDs {
		var fields map[string]json.RawMessage
		must(t, json.Unmarshal(checks[i], &fields))
		c := report.Checks[i]
		if c.ID != id {
			t.Fatalf("check %d is %s, want %s", i, c.ID, id)
		}
		var status Status
		must(t, json.Unmarshal(fields["status"], &status))
		counts[status]++
		wantKeys := "id,message,status"
		if status != Pass {
			wantKeys = "fix,id,message,status"
			var fix string
			must(t, json.Unmarshal(fields["fix"], &fix))
			if fix == "" || fix != c.Fix {
				t.Errorf("%s (%s) fix = %q, want a non-empty %q", id, status, fix, c.Fix)
			}
		}
		if got := strings.Join(sortedKeys(fields), ","); got != wantKeys {
			t.Errorf("%s (%s) has keys %q, want exactly %q", id, status, got, wantKeys)
		}
	}
	for _, status := range []Status{Pass, Warn, Fail, Skip} {
		if counts[status] == 0 {
			t.Errorf("the fixture produced no %s check; the per-status key check is incomplete", status)
		}
	}
	var summary map[string]json.RawMessage
	must(t, json.Unmarshal(top["summary"], &summary))
	if got := strings.Join(sortedKeys(summary), ","); got != "fail,pass,skip,warn" {
		t.Fatalf("summary keys = %q, want exactly the 4 counts", got)
	}
	want := Summary{Pass: counts[Pass], Warn: counts[Warn], Fail: counts[Fail], Skip: counts[Skip]}
	if report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestDoctorTextForm(t *testing.T) {
	report := Report{Checks: []Check{
		{ID: "host.one", Status: Pass, Message: "all good"},
		{ID: "host.two", Status: Warn, Message: "not running", Fix: "intuneme start"},
		{ID: "host.three", Status: Fail, Message: "missing", Fix: "intuneme start"},
		{ID: "host.four", Status: Skip, Message: "skipped: no config", Fix: "intuneme init"},
	}}
	want := []string{
		"pass host.one: all good",
		"warn host.two: not running", "  fix: intuneme start",
		"fail host.three: missing", "  fix: intuneme start",
		"skip host.four: skipped: no config", "  fix: intuneme init",
	}
	got := report.TextLines()
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestDoctorRunsOnlyReadCommands(t *testing.T) {
	f := newFixture(t)
	f.broker, f.notify, f.screencast = true, true, true
	report := f.run()
	for _, c := range report.Checks {
		if c.Status != Pass {
			t.Fatalf("fixture did not reach a pass: %+v", report.Checks)
		}
	}
	queried := false
	for _, call := range f.runner.calls {
		if call[0] == "machinectl" && len(call) == 3 && call[1] == "show" && call[2] == f.machine {
			queried = true
			continue
		}
		t.Errorf("doctor ran a command outside the read list: %v", call)
	}
	if !queried {
		t.Errorf("doctor made no machine state query; calls were %v", f.runner.calls)
	}
	if len(f.runner.attached) != 0 || len(f.runner.background) != 0 {
		t.Errorf("doctor ran an attached or background command: %v %v", f.runner.attached, f.runner.background)
	}
	readList := map[string]bool{
		"systemd-nspawn": true, "machinectl": true,
		"podman": true, "skopeo": true, "umoci": true, "docker": true,
	}
	if len(f.runner.lookups) == 0 {
		t.Fatal("doctor looked up no tool at all; the read-list check would be vacuous")
	}
	for _, name := range f.runner.lookups {
		if name == "sudo" || !readList[name] {
			t.Errorf("doctor looked up %q, outside the read list", name)
		}
	}
	if len(f.proxyCalls) != 3 {
		t.Errorf("asked about %v, want all 3 enabled proxies", f.proxyCalls)
	}
}
