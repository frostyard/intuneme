package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testRunner records every call the evaluator makes, including the two
// attached forms it must never use.
type testRunner struct {
	available  map[string]bool
	machineOut []byte
	machineErr error
	calls      [][]string
	attached   [][]string
	background [][]string
	lookups    []string
}

func (r *testRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if name == "machinectl" && len(args) == 2 && args[0] == "show" {
		if r.machineErr != nil {
			return r.machineOut, r.machineErr
		}
		return r.machineOut, nil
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

// fakeInfo is a stat result a test controls: the fixtures cannot create
// root-owned files, and the rootfs modes under test include special bits.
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

// failingFile opens fine and fails on read, so the evaluator's read path is
// exercised without a race on the path.
type failingFile struct{ info fakeInfo }

func (failingFile) Read([]byte) (int, error)     { return 0, errors.New("read failed") }
func (failingFile) Close() error                 { return nil }
func (f failingFile) Stat() (os.FileInfo, error) { return f.info, nil }

type proxyAnswer struct {
	state  ProxyState
	detail string
}

type paths struct {
	helperDir string
	helper    string
	machine   string
	helperCfg string
	rule      string
	polkit    string
	yubi      string
	video     string
	x11Dir    string
}

// fixture builds one inert host tree: temporary directories, fake stat results
// for the root-owned files and a recording runner. Nothing outside the
// temporary directory is touched.
type fixture struct {
	t     *testing.T
	base  string
	root  string
	home  string
	rtdir string
	uid   int

	machine string

	configFile  bool
	configBody  string
	configAsDir bool
	openErr     map[string]error
	readFail    bool

	rootfsKind string // "" (directory), "absent" or "file"
	rootfsMode os.FileMode
	rootfsUID  uint32
	rootfsGID  uint32

	helperFiles      bool
	helperAsDir      bool
	helperConfigGone bool
	helperMode       os.FileMode
	helperUID        uint32
	helperConfigBody string
	helperMachine    string
	helperRootfs     string
	helperConfigUID  uint32

	ruleState   string
	polkitState string
	udevYubi    string
	udevVideo   string

	nspawnAvailable     bool
	machinectlAvailable bool
	imageTool           bool

	waylandEnv    string
	waylandSocket bool
	display       string
	x11Socket     bool
	x11Number     string
	audioSocket   bool
	pulseSocket   bool
	noRuntimeDir  bool

	broker     bool
	notify     bool
	screencast bool
	proxy      map[string]proxyAnswer
	proxyCalls []string

	machineOut []byte
	machineErr error

	deny      map[string]error
	overrides map[string]os.FileInfo

	runner *testRunner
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

func socket(t *testing.T, path string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	listener, err := net.Listen("unix", path)
	must(t, err)
	t.Cleanup(func() { _ = listener.Close() })
}

func swap[T any](t *testing.T, target *T, value T) {
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	f := &fixture{
		t: t, base: base,
		root:  filepath.Join(base, "data", "intuneme"),
		home:  filepath.Join(base, "home"),
		rtdir: filepath.Join(base, "run"),
		uid:   os.Getuid(), machine: "docmachine",
		configFile:  true,
		rootfsMode:  0o755,
		helperFiles: true, helperMode: 0o755,
		ruleState: "present", polkitState: "present",
		udevYubi: "present", udevVideo: "present",
		nspawnAvailable: true, machinectlAvailable: true, imageTool: true,
		waylandEnv: "wayland-0", waylandSocket: true,
		x11Number: "0", audioSocket: true,
		proxy:      make(map[string]proxyAnswer),
		openErr:    make(map[string]error),
		deny:       make(map[string]error),
		overrides:  make(map[string]os.FileInfo),
		machineOut: []byte("Name=docmachine\n"),
	}
	f.helperMachine = f.machine
	f.helperRootfs = f.rootfsPath()
	f.helperConfigUID = uint32(f.uid)
	f.runner = &testRunner{
		available:  map[string]bool{},
		machineOut: f.machineOut,
	}
	return f
}

func (f *fixture) p() paths {
	return paths{
		helperDir: filepath.Join(f.base, "paths", "libexec"),
		rule:      filepath.Join(f.base, "paths", "sudoers-intuneme-exec"),
		polkit:    filepath.Join(f.base, "paths", "polkit-50-intuneme.rules"),
		yubi:      filepath.Join(f.base, "paths", "70-intuneme-yubikey.rules"),
		video:     filepath.Join(f.base, "paths", "70-intuneme-video.rules"),
		x11Dir:    filepath.Join(f.base, "paths", ".X11-unix"),
		helper:    filepath.Join(f.base, "paths", "libexec", "nsenter-exec"),
		machine:   filepath.Join(f.base, "paths", "libexec", "machine-exec"),
		helperCfg: filepath.Join(f.base, "paths", "libexec", "nsenter-exec.toml"),
	}
}

func (f *fixture) rootfsPath() string { return filepath.Join(f.root, "rootfs") }
func (f *fixture) configPath() string { return filepath.Join(f.root, "config.toml") }

// apply creates the tree and replaces the package seams, then returns the
// options the evaluator runs with.
func (f *fixture) apply() Options {
	f.t.Helper()
	p := f.p()
	mkdir(f.t, f.root, f.home, f.rtdir, p.helperDir, p.x11Dir)

	if f.rootfsKind != "absent" {
		if f.rootfsKind == "file" {
			write(f.t, f.rootfsPath(), "not a directory", 0o644)
		} else {
			mkdir(f.t, f.rootfsPath())
		}
		// The evaluator stats the resolved path, so the override is keyed by
		// that path too.
		resolved, err := filepath.EvalSymlinks(f.rootfsPath())
		must(f.t, err)
		mode := f.rootfsMode
		if f.rootfsKind != "file" {
			mode = os.ModeDir | f.rootfsMode
		}
		f.overrides[resolved] = fakeInfo{name: "rootfs", mode: mode, uid: f.rootfsUID, gid: f.rootfsGID}
	}

	switch {
	case f.configAsDir:
		mkdir(f.t, f.configPath())
	case f.configFile:
		body := f.configBody
		if body == "" {
			body = fmt.Sprintf("machine_name = %q\nrootfs_path = %q\nhost_uid = %d\nhost_user = %q\nbroker_proxy = %t\nnotify_proxy = %t\nscreencast_proxy = %t\n",
				f.machine, f.rootfsPath(), f.uid, "tester", f.broker, f.notify, f.screencast)
		}
		write(f.t, f.configPath(), body, 0o644)
	}

	if f.helperFiles {
		write(f.t, p.helper, "helper", 0o755)
		write(f.t, p.machine, "helper", 0o755)
		helperMode := f.helperMode
		if f.helperAsDir {
			helperMode = os.ModeDir | 0o755
		}
		f.overrides[p.helper] = fakeInfo{name: "nsenter-exec", mode: helperMode, uid: f.helperUID}
		f.overrides[p.machine] = fakeInfo{name: "machine-exec", mode: helperMode, uid: f.helperUID}
		if !f.helperConfigGone {
			body := f.helperConfigBody
			if body == "" {
				body = fmt.Sprintf("machine = %q\nuser = %q\nuid = %d\ngid = %d\nhome = %q\nrootfs = %q\n",
					f.helperMachine, "tester", f.helperConfigUID, f.helperConfigUID, "/home/tester", f.helperRootfs)
			}
			write(f.t, p.helperCfg, body, 0o644)
			f.overrides[p.helperCfg] = fakeInfo{name: "nsenter-exec.toml", mode: 0o644, uid: f.helperUID}
		}
	}

	applyState(f.t, p.rule, f.ruleState, f.deny, "rule")
	applyState(f.t, p.polkit, f.polkitState, f.deny, "polkit")
	applyState(f.t, p.yubi, f.udevYubi, f.deny, "yubi")
	applyState(f.t, p.video, f.udevVideo, f.deny, "video")

	swap(f.t, &helperPath, p.helper)
	swap(f.t, &machineHelperPath, p.machine)
	swap(f.t, &helperConfigPath, p.helperCfg)
	swap(f.t, &sudoersRulePath, p.rule)
	swap(f.t, &polkitRulePath, p.polkit)
	swap(f.t, &x11SocketDir, p.x11Dir)
	swap(f.t, &udevRulesPath, func() string { return p.yubi })
	swap(f.t, &udevVideoRulesPath, func() string { return p.video })

	if f.waylandSocket && f.waylandEnv != "" {
		socket(f.t, filepath.Join(f.rtdir, f.waylandEnv))
	}
	if f.x11Socket {
		socket(f.t, filepath.Join(p.x11Dir, "X"+f.x11Number))
	}
	if f.audioSocket {
		socket(f.t, filepath.Join(f.rtdir, "pipewire-0"))
	}
	if f.pulseSocket {
		socket(f.t, filepath.Join(f.rtdir, "pulse", "native"))
	}

	f.t.Setenv("HOME", f.home)
	f.t.Setenv("WAYLAND_DISPLAY", f.waylandEnv)
	f.t.Setenv("DISPLAY", f.display)
	if f.noRuntimeDir {
		f.t.Setenv("XDG_RUNTIME_DIR", "")
	} else {
		f.t.Setenv("XDG_RUNTIME_DIR", f.rtdir)
	}

	f.runner.available["systemd-nspawn"] = f.nspawnAvailable
	f.runner.available["machinectl"] = f.machinectlAvailable
	f.runner.available["podman"] = f.imageTool
	f.runner.machineOut = f.machineOut
	f.runner.machineErr = f.machineErr

	return Options{
		Root:   f.root,
		Runner: f.runner,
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
			if err, ok := f.openErr[path]; ok {
				return nil, err
			}
			if f.readFail && path == f.configPath() {
				return failingFile{info: fakeInfo{name: "config.toml", mode: 0o644}}, nil
			}
			return openConfig(path)
		},
		ProxyStatus: func(name string) (ProxyState, string) {
			f.proxyCalls = append(f.proxyCalls, name)
			answer, ok := f.proxy[name]
			if !ok {
				return ProxyRunning, "running"
			}
			return answer.state, answer.detail
		},
	}
}

func applyState(t *testing.T, path, state string, deny map[string]error, label string) {
	t.Helper()
	switch state {
	case "present":
		write(t, path, label, 0o644)
	case "dir":
		mkdir(t, path)
	case "eacces":
		deny[path] = &os.PathError{Op: "stat", Path: path, Err: syscall.EACCES}
	}
}

func (f *fixture) run() Report {
	f.t.Helper()
	return Run(f.apply())
}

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

func TestDoctorHostChecks(t *testing.T) {
	tests := []struct {
		name     string
		id       string
		mutate   func(*fixture)
		want     Status
		wantText string
		wantFix  string
	}{
		{name: "nspawn pass", id: "host.nspawn", want: Pass, wantText: "systemd-nspawn"},
		{name: "systemd-nspawn missing alone", id: "host.nspawn",
			mutate: func(f *fixture) { f.nspawnAvailable = false }, want: Fail, wantText: "systemd-nspawn", wantFix: "systemd-container"},
		{name: "machinectl missing alone", id: "host.nspawn",
			mutate: func(f *fixture) { f.machinectlAvailable = false }, want: Fail, wantText: "machinectl", wantFix: "systemd-container"},
		{name: "image tool pass", id: "host.image-tool", want: Pass, wantText: "podman"},
		{name: "image tool missing after init", id: "host.image-tool",
			mutate: func(f *fixture) { f.imageTool = false }, want: Warn, wantText: "recreate", wantFix: "podman"},
		{name: "image tool missing before init", id: "host.image-tool",
			mutate: func(f *fixture) { f.configFile = false; f.imageTool = false }, want: Fail, wantText: "cannot pull", wantFix: "podman"},
		{name: "display pass", id: "host.display", want: Pass, wantText: "Wayland"},
		{name: "display headless", id: "host.display",
			mutate: func(f *fixture) { f.waylandSocket = false; f.waylandEnv = "" }, want: Fail, wantText: "graphical session", wantFix: "graphical session"},
		{name: "audio pass", id: "host.audio", want: Pass, wantText: "pipewire-0"},
		{name: "pulseaudio only passes", id: "host.audio",
			mutate: func(f *fixture) { f.audioSocket = false; f.pulseSocket = true }, want: Pass, wantText: "pulse/native"},
		{name: "audio missing", id: "host.audio",
			mutate: func(f *fixture) { f.audioSocket = false }, want: Warn, wantText: "PipeWire", wantFix: "PipeWire"},
		{name: "audio without runtime dir", id: "host.audio",
			mutate: func(f *fixture) { f.noRuntimeDir = true }, want: Warn, wantText: "XDG_RUNTIME_DIR"},
		{name: "config pass", id: "host.config", want: Pass, wantText: "is valid"},
		{name: "config absent", id: "host.config",
			mutate: func(f *fixture) { f.configFile = false }, want: Warn, wantText: "not initialized", wantFix: "intuneme init"},
		{name: "rootfs pass", id: "host.rootfs", want: Pass, wantText: "0:0"},
		{name: "rootfs is a file", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsKind = "file" }, want: Warn, wantText: "not a directory", wantFix: "intuneme start"},
		{name: "rootfs wrong GID", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsGID = 100 }, want: Warn, wantText: "100", wantFix: "intuneme start"},
		{name: "rootfs mode 0775", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsMode = 0o775 }, want: Warn, wantText: "0775", wantFix: "intuneme start"},
		{name: "rootfs mode 02755", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsMode = os.ModeSetgid | 0o755 }, want: Warn, wantText: "02755", wantFix: "intuneme start"},
		{name: "rootfs mode 01755", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsMode = os.ModeSticky | 0o755 }, want: Warn, wantText: "01755", wantFix: "intuneme start"},
		{name: "rootfs mode 04755", id: "host.rootfs",
			mutate: func(f *fixture) { f.rootfsMode = os.ModeSetuid | 0o755 }, want: Warn, wantText: "04755", wantFix: "intuneme start"},
		{name: "helpers pass", id: "host.helpers", want: Pass, wantText: "sudoers rule"},
		{name: "helpers missing", id: "host.helpers",
			mutate: func(f *fixture) { f.helperFiles = false }, want: Fail, wantText: "cannot stat", wantFix: "intuneme start"},
		{name: "polkit pass", id: "host.polkit", want: Pass, wantText: "is installed"},
		{name: "polkit absent", id: "host.polkit",
			mutate: func(f *fixture) { f.polkitState = "absent" }, want: Fail, wantText: "is missing", wantFix: "intuneme start"},
		{name: "polkit unreadable", id: "host.polkit",
			mutate: func(f *fixture) { f.polkitState = "eacces" }, want: Skip, wantText: "could not be read"},
		{name: "container pass", id: "host.container", want: Pass, wantText: "is running"},
		{name: "container unknown", id: "host.container",
			mutate: func(f *fixture) {
				f.machineOut = []byte("Could not get path to machine: No machine 'docmachine' known\n")
				f.machineErr = errors.New("exit status 1")
			}, want: Warn, wantText: "not running", wantFix: "intuneme start"},
		{name: "proxies pass", id: "host.proxies",
			mutate: func(f *fixture) { f.broker = true }, want: Pass, wantText: "broker"},
		{name: "proxies none enabled", id: "host.proxies", want: Skip, wantText: "no proxy"},
		{name: "udev pass", id: "host.udev", want: Pass, wantText: "udev rules"},
		{name: "udev video rule missing", id: "host.udev",
			mutate: func(f *fixture) { f.udevVideo = "absent" }, want: Warn, wantText: "not installed", wantFix: "intuneme udev install"},
		{name: "udev yubikey rule missing", id: "host.udev",
			mutate: func(f *fixture) { f.udevYubi = "absent" }, want: Warn, wantText: "not installed", wantFix: "intuneme udev install"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			c := checkByID(t, f.run(), tt.id)
			if c.Status != tt.want {
				t.Fatalf("%s status = %s, want %s (message %q)", tt.id, c.Status, tt.want, c.Message)
			}
			if c.Status != Pass && c.Fix == "" {
				t.Errorf("%s is %s without a fix", tt.id, c.Status)
			}
			if tt.wantText != "" && !strings.Contains(c.Message, tt.wantText) {
				t.Errorf("%s message %q does not contain %q", tt.id, c.Message, tt.wantText)
			}
			if tt.wantFix != "" && !strings.Contains(c.Fix, tt.wantFix) {
				t.Errorf("%s fix %q does not contain %q", tt.id, c.Fix, tt.wantFix)
			}
		})
	}
}

func TestDoctorDisplayIsReal(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*fixture)
		want   Status
	}{
		{name: "headless", mutate: func(f *fixture) {
			f.waylandEnv = ""
			f.waylandSocket = false
		}, want: Fail},
		{name: "environment without sockets", mutate: func(f *fixture) {
			f.waylandSocket = false
			f.display = ":0"
		}, want: Fail},
		{name: "WAYLAND_DISPLAY without a socket", mutate: func(f *fixture) {
			f.waylandSocket = false
		}, want: Fail},
		{name: "DISPLAY without an X socket", mutate: func(f *fixture) {
			f.waylandEnv = ""
			f.waylandSocket = false
			f.display = ":0"
		}, want: Fail},
		{name: "remote DISPLAY with a local X socket", mutate: func(f *fixture) {
			f.waylandEnv = ""
			f.waylandSocket = false
			f.display = "otherhost:0"
			f.x11Socket = true
		}, want: Fail},
		{name: "wayland socket", want: Pass},
		{name: "X socket for a local DISPLAY", mutate: func(f *fixture) {
			f.waylandEnv = ""
			f.waylandSocket = false
			f.display = ":0"
			f.x11Socket = true
		}, want: Pass},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.mutate != nil {
				tt.mutate(f)
			}
			c := checkByID(t, f.run(), "host.display")
			if c.Status != tt.want {
				t.Fatalf("status = %s, want %s (%q)", c.Status, tt.want, c.Message)
			}
		})
	}
}

func TestDoctorConfigStates(t *testing.T) {
	t.Run("a leftover rootfs warns and names it", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		c := checkByID(t, f.run(), "host.config")
		if c.Status == Pass {
			t.Fatalf("check = %+v, want a non-pass without a config", c)
		}
		if c.Status != Warn || !strings.Contains(c.Message, "leftover rootfs") ||
			!strings.Contains(c.Message, f.rootfsPath()) {
			t.Fatalf("check = %+v, want a warn naming the leftover rootfs", c)
		}
	})
	t.Run("an unreadable config fails", func(t *testing.T) {
		f := newFixture(t)
		f.openErr[f.configPath()] = &os.PathError{Op: "open", Path: f.configPath(), Err: syscall.EACCES}
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Fail || !strings.Contains(c.Message, "cannot open") {
			t.Fatalf("check = %+v, want a fail with the open error", c)
		}
	})
	t.Run("an invalid config fails", func(t *testing.T) {
		f := newFixture(t)
		f.configBody = "not toml {{{\n"
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Fail || !strings.Contains(c.Message, "is invalid") {
			t.Fatalf("check = %+v, want a fail naming the decode error", c)
		}
	})
	t.Run("a config without a rootfs warns", func(t *testing.T) {
		f := newFixture(t)
		f.rootfsKind = "absent"
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Warn || !strings.Contains(c.Message, "missing") || !strings.Contains(c.Fix, "intuneme init") {
			t.Fatalf("check = %+v, want a warn with the init fix", c)
		}
	})
	t.Run("a failed read never falls back to defaults", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		f.readFail = true
		// The default rootfs directory exists, so taking Load's defaults would
		// report the host as initialized.
		report := f.run()
		c := checkByID(t, report, "host.config")
		if c.Status != Fail || !strings.Contains(c.Message, "cannot read") {
			t.Fatalf("check = %+v, want a fail with the read error", c)
		}
		if rootfs := checkByID(t, report, "host.rootfs"); rootfs.Status != Skip {
			t.Fatalf("host.rootfs status = %s, want skip: a failed read must not pass as initialized", rootfs.Status)
		}
	})
	t.Run("a config that is a directory fails", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		f.configAsDir = true
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Fail || !strings.Contains(c.Message, "not a regular file") {
			t.Fatalf("check = %+v, want a fail naming the file type", c)
		}
	})
}

func TestDoctorImageToolNeedsInit(t *testing.T) {
	t.Run("no config fails", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		f.imageTool = false
		c := checkByID(t, f.run(), "host.image-tool")
		if c.Status != Fail || !strings.Contains(c.Message, "cannot pull") {
			t.Fatalf("check = %+v, want a fail that init cannot pull", c)
		}
	})
	t.Run("unreadable config fails", func(t *testing.T) {
		f := newFixture(t)
		f.openErr[f.configPath()] = &os.PathError{Op: "open", Path: f.configPath(), Err: syscall.EACCES}
		f.imageTool = false
		if c := checkByID(t, f.run(), "host.image-tool"); c.Status != Fail {
			t.Fatalf("status = %s, want fail (%q)", c.Status, c.Message)
		}
	})
	t.Run("config without a rootfs fails", func(t *testing.T) {
		f := newFixture(t)
		f.rootfsKind = "absent"
		f.imageTool = false
		if c := checkByID(t, f.run(), "host.image-tool"); c.Status != Fail {
			t.Fatalf("status = %s, want fail (%q)", c.Status, c.Message)
		}
	})
	t.Run("initialized host warns", func(t *testing.T) {
		f := newFixture(t)
		f.imageTool = false
		c := checkByID(t, f.run(), "host.image-tool")
		if c.Status != Warn || !strings.Contains(c.Message, "recreate") {
			t.Fatalf("check = %+v, want a warn about recreate", c)
		}
	})
}

func TestDoctorHelpersStates(t *testing.T) {
	t.Run("unreadable rule is not a failure", func(t *testing.T) {
		f := newFixture(t)
		f.ruleState = "eacces"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status == Fail || !strings.Contains(c.Message, "could not be read") {
			t.Fatalf("check = %+v, want a non-failure that says the rule could not be read", c)
		}
	})
	t.Run("absent rule fails", func(t *testing.T) {
		f := newFixture(t)
		f.ruleState = "absent"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "missing") {
			t.Fatalf("check = %+v, want a fail naming the missing rule", c)
		}
	})
	t.Run("rule is a directory", func(t *testing.T) {
		f := newFixture(t)
		f.ruleState = "dir"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "not a regular file") {
			t.Fatalf("check = %+v, want a fail naming the rule's file type", c)
		}
	})
	t.Run("missing helper config fails", func(t *testing.T) {
		f := newFixture(t)
		f.helperConfigGone = true
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "cannot stat") {
			t.Fatalf("check = %+v, want a fail naming the missing config", c)
		}
	})
	t.Run("helper config does not parse", func(t *testing.T) {
		f := newFixture(t)
		f.helperConfigBody = "not toml {{{\n"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "does not load") {
			t.Fatalf("check = %+v, want a fail that the config does not load", c)
		}
	})
	t.Run("helper is a directory", func(t *testing.T) {
		f := newFixture(t)
		f.helperAsDir = true
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "not a regular file") {
			t.Fatalf("check = %+v, want a fail naming the helper's file type", c)
		}
	})
	t.Run("helper not owned by root fails", func(t *testing.T) {
		f := newFixture(t)
		f.helperUID = uint32(f.uid) + 1000
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "not root") {
			t.Fatalf("check = %+v, want a fail about the owner", c)
		}
	})
	t.Run("group-writable helper fails", func(t *testing.T) {
		f := newFixture(t)
		f.helperMode = 0o775
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "group- or world-writable") {
			t.Fatalf("check = %+v, want a fail about the writable mode", c)
		}
	})
	t.Run("world-writable helper fails", func(t *testing.T) {
		f := newFixture(t)
		f.helperMode = 0o757
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Fail || !strings.Contains(c.Message, "group- or world-writable") {
			t.Fatalf("check = %+v, want a fail about the writable mode", c)
		}
	})
	t.Run("another machine warns and names it", func(t *testing.T) {
		f := newFixture(t)
		f.helperMachine = "othermachine"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Warn || !strings.Contains(c.Message, "othermachine") || !strings.Contains(c.Fix, "--root") {
			t.Fatalf("check = %+v, want a warn naming the other machine and this root", c)
		}
	})
	t.Run("another rootfs warns and names it", func(t *testing.T) {
		f := newFixture(t)
		other := filepath.Join(f.base, "other", "rootfs")
		f.helperRootfs = other
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Warn || !strings.Contains(c.Message, other) {
			t.Fatalf("check = %+v, want a warn naming the other rootfs", c)
		}
	})
	t.Run("another UID warns and names it", func(t *testing.T) {
		f := newFixture(t)
		f.helperConfigUID = uint32(f.uid) + 1
		c := checkByID(t, f.run(), "host.helpers")
		want := fmt.Sprintf("uid %d", f.uid+1)
		if c.Status != Warn || !strings.Contains(c.Message, want) {
			t.Fatalf("check = %+v, want a warn naming %q", c, want)
		}
	})
	t.Run("a mismatch never hides an unreadable rule", func(t *testing.T) {
		f := newFixture(t)
		f.helperMachine = "othermachine"
		f.ruleState = "eacces"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Warn {
			t.Fatalf("status = %s, want warn (%q)", c.Status, c.Message)
		}
		if !strings.Contains(c.Message, "othermachine") || !strings.Contains(c.Message, "could not be read") {
			t.Fatalf("message %q does not name both the mismatch and the unreadable rule", c.Message)
		}
	})
}

func TestDoctorMachineQueryError(t *testing.T) {
	t.Run("unknown machine is a stopped container", func(t *testing.T) {
		f := newFixture(t)
		f.broker = true
		f.machineOut = []byte("Could not get path to machine: No machine 'docmachine' known\n")
		f.machineErr = errors.New("exit status 1")
		report := f.run()
		if c := checkByID(t, report, "host.container"); c.Status != Warn || !strings.Contains(c.Message, "not running") {
			t.Fatalf("host.container = %+v, want a warn saying not running", c)
		}
		for _, id := range []string{"host.proxies", "host.udev"} {
			c := checkByID(t, report, id)
			if c.Status != Skip || !strings.Contains(c.Message, "not running") {
				t.Fatalf("%s = %+v, want a skip naming the stopped container", id, c)
			}
		}
	})
	t.Run("a failed query keeps its error", func(t *testing.T) {
		f := newFixture(t)
		f.broker = true
		f.machineErr = errors.New("machinectl: D-Bus connection failed")
		report := f.run()
		c := checkByID(t, report, "host.container")
		if c.Status != Warn || !strings.Contains(c.Message, "D-Bus connection failed") {
			t.Fatalf("host.container = %+v, want a warn with the query error", c)
		}
		if strings.Contains(c.Message, "not running") {
			t.Fatalf("host.container message %q reports a failed query as not running", c.Message)
		}
		for _, id := range []string{"host.proxies", "host.udev"} {
			got := checkByID(t, report, id)
			if got.Status != Skip || !strings.Contains(got.Message, "D-Bus connection failed") {
				t.Fatalf("%s = %+v, want a skip naming the query error", id, got)
			}
		}
	})
}

func TestDoctorAsksOnlyEnabledProxies(t *testing.T) {
	t.Run("notification only", func(t *testing.T) {
		f := newFixture(t)
		f.notify = true
		c := checkByID(t, f.run(), "host.proxies")
		if c.Status != Pass {
			t.Fatalf("status = %s, want pass (%q)", c.Status, c.Message)
		}
		if got := strings.Join(f.proxyCalls, ","); got != ProxyNotify {
			t.Fatalf("asked about %q, want only the enabled notify proxy", got)
		}
	})
	t.Run("screencast only", func(t *testing.T) {
		f := newFixture(t)
		f.screencast = true
		c := checkByID(t, f.run(), "host.proxies")
		if c.Status != Pass {
			t.Fatalf("status = %s, want pass (%q)", c.Status, c.Message)
		}
		if got := strings.Join(f.proxyCalls, ","); got != ProxyScreencast {
			t.Fatalf("asked about %q, want only the enabled screencast proxy", got)
		}
	})
	t.Run("broker disabled is never asked", func(t *testing.T) {
		f := newFixture(t)
		f.notify = true
		f.broker = false
		f.proxy[ProxyBroker] = proxyAnswer{state: ProxyStopped, detail: "not running"}
		f.run()
		for _, name := range f.proxyCalls {
			if name == ProxyBroker {
				t.Fatalf("asked about the disabled broker proxy: %v", f.proxyCalls)
			}
		}
	})
	t.Run("a stopped proxy warns with stop then start", func(t *testing.T) {
		f := newFixture(t)
		f.broker = true
		f.proxy[ProxyBroker] = proxyAnswer{state: ProxyStopped, detail: "PID file is stale"}
		c := checkByID(t, f.run(), "host.proxies")
		if c.Status != Warn || !strings.Contains(c.Message, "not running") {
			t.Fatalf("check = %+v, want a warn that the proxy is not running", c)
		}
		if !strings.Contains(c.Fix, "intuneme stop") || !strings.Contains(c.Fix, "intuneme start") {
			t.Fatalf("fix %q does not name stop then start", c.Fix)
		}
	})
	t.Run("an unknown proxy warns", func(t *testing.T) {
		f := newFixture(t)
		f.broker = true
		f.proxy[ProxyBroker] = proxyAnswer{state: ProxyUnknown, detail: "no session bus"}
		c := checkByID(t, f.run(), "host.proxies")
		if c.Status != Warn || !strings.Contains(c.Message, "unknown") {
			t.Fatalf("check = %+v, want a warn that the state is unknown", c)
		}
	})
	t.Run("no proxy enabled asks nothing", func(t *testing.T) {
		f := newFixture(t)
		c := checkByID(t, f.run(), "host.proxies")
		if c.Status != Skip {
			t.Fatalf("status = %s, want skip (%q)", c.Status, c.Message)
		}
		if len(f.proxyCalls) != 0 {
			t.Fatalf("asked about %v with no proxy enabled", f.proxyCalls)
		}
	})
}

func TestDoctorBeforeInit(t *testing.T) {
	f := newFixture(t)
	f.configFile = false
	f.rootfsKind = "absent"
	report := f.run()
	if len(report.Checks) != len(hostCheckIDs) {
		t.Fatalf("got %d checks, want %d", len(report.Checks), len(hostCheckIDs))
	}
	for i, id := range hostCheckIDs {
		if report.Checks[i].ID != id {
			t.Fatalf("check %d is %s, want %s", i, report.Checks[i].ID, id)
		}
	}
	for i := range 4 {
		if report.Checks[i].Status == Skip {
			t.Errorf("%s is skip before init; want it to run", report.Checks[i].ID)
		}
	}
	if got := checkByID(t, report, "host.config"); got.Status != Warn {
		t.Errorf("host.config status = %s, want warn", got.Status)
	}
	for _, c := range report.Checks[5:] {
		if c.Status != Skip {
			t.Errorf("%s status = %s, want skip", c.ID, c.Status)
		}
	}
}

func TestDoctorReportJSON(t *testing.T) {
	f := newFixture(t)
	f.broker = true
	f.proxy[ProxyBroker] = proxyAnswer{state: ProxyUnknown, detail: "no session bus"}
	f.polkitState = "eacces"
	f.nspawnAvailable = false
	report := f.run()

	raw, err := json.Marshal(report)
	must(t, err)
	var top map[string]json.RawMessage
	must(t, json.Unmarshal(raw, &top))
	if got := sortedKeys(top); strings.Join(got, ",") != "checks,summary" {
		t.Fatalf("report keys = %v, want exactly checks and summary", got)
	}

	var checks []json.RawMessage
	must(t, json.Unmarshal(top["checks"], &checks))
	if len(checks) != len(hostCheckIDs) {
		t.Fatalf("got %d checks, want %d", len(checks), len(hostCheckIDs))
	}
	statuses := make(map[Status]int)
	for i, id := range hostCheckIDs {
		var fields map[string]json.RawMessage
		must(t, json.Unmarshal(checks[i], &fields))
		c := report.Checks[i]
		if c.ID != id {
			t.Fatalf("check %d is %s, want %s", i, c.ID, id)
		}
		var status Status
		must(t, json.Unmarshal(fields["status"], &status))
		statuses[status]++
		want := map[string]bool{"id": true, "status": true, "message": true}
		if status != Pass {
			want["fix"] = true
		}
		for key := range want {
			if _, ok := fields[key]; !ok {
				t.Errorf("%s (%s) has no %q key: %v", id, status, key, sortedKeys(fields))
			}
		}
		if len(fields) != len(want) {
			t.Errorf("%s (%s) has keys %v, want exactly %d", id, status, sortedKeys(fields), len(want))
		}
		if status != Pass {
			var fix string
			must(t, json.Unmarshal(fields["fix"], &fix))
			if fix == "" {
				t.Errorf("%s (%s) has an empty fix", id, status)
			}
			if c.Fix != fix {
				t.Errorf("%s fix = %q, want %q", id, fix, c.Fix)
			}
		}
	}
	for _, status := range []Status{Pass, Warn, Fail, Skip} {
		if statuses[status] == 0 {
			t.Errorf("the fixture produced no %s check; the per-status key check is incomplete", status)
		}
	}

	var summary map[string]json.RawMessage
	must(t, json.Unmarshal(top["summary"], &summary))
	if len(summary) != 4 {
		t.Fatalf("summary keys = %v, want exactly 4 counts", sortedKeys(summary))
	}
	want := Summary{
		Pass: statuses[Pass], Warn: statuses[Warn], Fail: statuses[Fail], Skip: statuses[Skip],
	}
	if report.Summary != want {
		t.Fatalf("summary = %+v, want %+v", report.Summary, want)
	}
	for key, n := range map[string]int{"pass": want.Pass, "warn": want.Warn, "fail": want.Fail, "skip": want.Skip} {
		var got int
		must(t, json.Unmarshal(summary[key], &got))
		if got != n {
			t.Errorf("summary %s = %d, want %d", key, got, n)
		}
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
		"warn host.two: not running",
		"  fix: intuneme start",
		"fail host.three: missing",
		"  fix: intuneme start",
		"skip host.four: skipped: no config",
		"  fix: intuneme init",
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
	for _, line := range got {
		if strings.HasPrefix(line, "fix: ") {
			t.Errorf("fix line %q is not indented by two spaces", line)
		}
	}
}

func TestDoctorRunsOnlyReadCommands(t *testing.T) {
	f := newFixture(t)
	f.broker = true
	f.notify = true
	f.screencast = true
	report := f.run()
	if report.HasFailure() {
		t.Fatalf("fixture failed: %+v", report.Checks)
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
	for _, call := range f.runner.calls {
		if call[0] == "sudo" {
			t.Errorf("doctor ran sudo: %v", call)
		}
	}
	if len(f.runner.attached) != 0 {
		t.Errorf("doctor ran an attached command: %v", f.runner.attached)
	}
	if len(f.runner.background) != 0 {
		t.Errorf("doctor ran a background command: %v", f.runner.background)
	}
	if len(f.proxyCalls) != 3 {
		t.Errorf("asked about %v, want all 3 enabled proxies", f.proxyCalls)
	}
}
