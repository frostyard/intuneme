package doctor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type testRunner struct {
	available       map[string]bool
	runCalls        [][]string
	attachedCalls   [][]string
	backgroundCalls [][]string
	machineRunning  bool
}

func (r *testRunner) Run(name string, args ...string) ([]byte, error) {
	r.runCalls = append(r.runCalls, append([]string{name}, args...))
	if name == "machinectl" && len(args) > 0 && args[0] == "show" {
		if !r.machineRunning {
			return nil, errors.New("machine not found")
		}
		return []byte("Name=docmachine\n"), nil
	}
	return nil, nil
}
func (r *testRunner) RunAttached(name string, args ...string) error {
	r.attachedCalls = append(r.attachedCalls, append([]string{name}, args...))
	return nil
}
func (r *testRunner) RunBackground(name string, args ...string) error {
	r.backgroundCalls = append(r.backgroundCalls, append([]string{name}, args...))
	return nil
}
func (r *testRunner) LookPath(name string) (string, error) {
	if r.available[name] {
		return "/usr/bin/" + name, nil
	}
	return "", fmt.Errorf("not found: %s", name)
}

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

type fixture struct {
	t                   *testing.T
	root                string
	home                string
	runtime             string
	uid                 int
	machine             string
	configFile          bool
	configEmpty         bool
	configBody          string
	rootfs              bool
	rootfsUID           uint32
	helperFiles         bool
	helperUID           uint32
	helperConfigMachine string
	helperConfigRootfs  string
	helperConfigUID     uint32
	ruleState           string
	polkitState         string
	machineRunning      bool
	broker              bool
	proxyRunning        bool
	udevVideo           bool
	availableNspawn     bool
	availableImage      bool
	wayland             bool
	x11                 bool
	display             string
	audio               bool
	deny                map[string]error
	runner              *testRunner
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
		t: t, root: filepath.Join(base, "data", "intuneme"), home: filepath.Join(base, "home"),
		runtime: filepath.Join(base, "run"), uid: os.Getuid(), machine: "docmachine",
		configFile: true, rootfs: true, helperFiles: true,
		helperConfigMachine: "docmachine", helperConfigUID: uint32(os.Getuid()),
		ruleState: "present", polkitState: "present", machineRunning: true,
		proxyRunning: true, udevVideo: true, availableNspawn: true,
		availableImage: true, wayland: true, deny: make(map[string]error),
	}
	f.helperConfigRootfs = filepath.Join(f.root, "rootfs")
	f.runner = &testRunner{
		available:      map[string]bool{"systemd-nspawn": true, "machinectl": true, "podman": true},
		machineRunning: true,
	}
	return f
}
func (f *fixture) apply() {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "paths")
	helperDir := filepath.Join(dir, "libexec")
	helperCfg := filepath.Join(helperDir, "nsenter-exec.toml")
	rule, polkit := filepath.Join(dir, "sudoers"), filepath.Join(dir, "polkit")
	yubi, video := filepath.Join(dir, "udev-yubikey"), filepath.Join(dir, "udev-video")
	x11Dir := filepath.Join(dir, "x11")
	mkdir(f.t, f.root, f.runtime, helperDir, x11Dir)
	swap(f.t, &statPath, os.Stat)
	swap(f.t, &helperPath, filepath.Join(helperDir, "nsenter-exec"))
	swap(f.t, &machineHelperPath, filepath.Join(helperDir, "machine-exec"))
	swap(f.t, &helperConfigPath, helperCfg)
	swap(f.t, &sudoersRulePath, rule)
	swap(f.t, &polkitRulePath, polkit)
	swap(f.t, &x11SocketDir, x11Dir)
	swap(f.t, &udevRulesPath, func() string { return yubi })
	swap(f.t, &udevVideoRulesPath, func() string { return video })
	rootfs := filepath.Join(f.root, "rootfs")
	if f.rootfs {
		mkdir(f.t, rootfs)
	}
	if f.configFile {
		body := f.configBody
		if f.configEmpty {
			body = ""
		} else if body == "" {
			body = fmt.Sprintf("machine_name = %q\nrootfs_path = %q\nhost_uid = %d\nhost_user = %q\nbroker_proxy = %t\n",
				f.machine, rootfs, f.uid, "tester", f.broker)
		}
		write(f.t, filepath.Join(f.root, "config.toml"), body, 0o644)
	}
	if f.helperFiles {
		for _, path := range []string{helperPath, machineHelperPath} {
			write(f.t, path, "helper", 0o755)
		}
		write(f.t, helperConfigPath, fmt.Sprintf("machine = %q\nuser = %q\nuid = %d\ngid = %d\nhome = %q\nrootfs = %q\n",
			f.helperConfigMachine, "tester", f.helperConfigUID, f.helperConfigUID, "/home/tester", f.helperConfigRootfs), 0o644)
	}
	switch f.ruleState {
	case "present":
		write(f.t, rule, "rule", 0o440)
	case "eacces":
		f.deny[rule] = &os.PathError{Op: "stat", Path: rule, Err: syscall.EACCES}
	}
	switch f.polkitState {
	case "present":
		write(f.t, polkit, "rule", 0o644)
	case "eacces":
		f.deny[polkit] = &os.PathError{Op: "stat", Path: polkit, Err: syscall.EACCES}
	}
	write(f.t, yubi, "rule", 0o644)
	if f.udevVideo {
		write(f.t, video, "rule", 0o644)
	}
	overrides := make(map[string]os.FileInfo)
	if f.rootfs {
		overrides[rootfs] = fakeInfo{name: "rootfs", mode: os.ModeDir | 0o755, uid: f.rootfsUID}
	}
	if f.helperFiles {
		overrides[helperPath] = fakeInfo{name: "nsenter-exec", mode: 0o755, uid: f.helperUID}
		overrides[machineHelperPath] = fakeInfo{name: "machine-exec", mode: 0o755, uid: f.helperUID}
		overrides[helperConfigPath] = fakeInfo{name: "nsenter-exec.toml", mode: 0o644, uid: f.helperUID}
	}
	statPath = func(path string) (os.FileInfo, error) {
		if err, ok := f.deny[path]; ok {
			return nil, err
		}
		if info, ok := overrides[path]; ok {
			return info, nil
		}
		return os.Stat(path)
	}
	if f.wayland {
		socket(f.t, filepath.Join(f.runtime, "wayland-0"))
		f.t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	} else {
		f.t.Setenv("WAYLAND_DISPLAY", "")
	}
	if f.x11 {
		display := f.display
		if display == "" {
			display = ":0"
		}
		number, ok := localDisplayNumber(display)
		if !ok {
			f.t.Fatalf("fixture display %q is not local", display)
		}
		socket(f.t, filepath.Join(x11Dir, "X"+number))
		f.t.Setenv("DISPLAY", display)
	} else {
		f.t.Setenv("DISPLAY", f.display)
	}
	if f.audio {
		socket(f.t, filepath.Join(f.runtime, "pipewire-0"))
	}
	f.t.Setenv("HOME", f.home)
	f.t.Setenv("XDG_RUNTIME_DIR", f.runtime)
	f.runner.available["systemd-nspawn"] = f.availableNspawn
	f.runner.available["machinectl"] = f.availableNspawn
	f.runner.available["podman"] = f.availableImage
	f.runner.machineRunning = f.machineRunning
}
func (f *fixture) run() Report {
	f.t.Helper()
	f.apply()
	return Run(Options{
		Root: f.root, Runner: f.runner,
		ProxyStatus: func(string) (bool, string) {
			if f.proxyRunning {
				return true, "running"
			}
			return false, "not running"
		},
	})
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
		{name: "nspawn missing", id: "host.nspawn", mutate: func(f *fixture) { f.availableNspawn = false }, want: Fail, wantText: "systemd-container", wantFix: "systemd-container"},
		{name: "image tool pass", id: "host.image-tool", want: Pass, wantText: "podman"},
		{name: "image tool missing after init", id: "host.image-tool", mutate: func(f *fixture) { f.availableImage = false }, want: Warn, wantText: "recreate", wantFix: "podman"},
		{name: "image tool missing before init", id: "host.image-tool", mutate: func(f *fixture) { f.configFile = false; f.availableImage = false }, want: Fail, wantText: "cannot pull", wantFix: "podman"},
		{name: "display pass", id: "host.display", want: Pass, wantText: "Wayland"},
		{name: "display headless", id: "host.display", mutate: func(f *fixture) { f.wayland = false }, want: Fail, wantText: "graphical session", wantFix: "graphical session"},
		{name: "audio pass", id: "host.audio", mutate: func(f *fixture) { f.audio = true }, want: Pass, wantText: "audio socket"},
		{name: "audio missing", id: "host.audio", want: Warn, wantText: "PipeWire", wantFix: "PipeWire"},
		{name: "config pass", id: "host.config", want: Pass, wantText: "is valid"},
		{name: "config missing", id: "host.config", mutate: func(f *fixture) { f.configFile = false }, want: Warn, wantText: "not initialized", wantFix: "intuneme init"},
		{name: "rootfs pass", id: "host.rootfs", want: Pass, wantText: "0:0"},
		{name: "rootfs wrong owner", id: "host.rootfs", mutate: func(f *fixture) { f.rootfsUID = 12345 }, want: Warn, wantText: "owned by 12345", wantFix: "intuneme start"},
		{name: "helpers pass", id: "host.helpers", want: Pass, wantText: "sudoers rule"},
		{name: "helpers missing", id: "host.helpers", mutate: func(f *fixture) { f.helperFiles = false }, want: Fail, wantText: "cannot stat", wantFix: "intuneme start"},
		{name: "polkit pass", id: "host.polkit", want: Pass, wantText: "is installed"},
		{name: "polkit missing", id: "host.polkit", mutate: func(f *fixture) { f.polkitState = "absent" }, want: Fail, wantText: "is missing", wantFix: "intuneme start"},
		{name: "container pass", id: "host.container", want: Pass, wantText: "is running"},
		{name: "container stopped", id: "host.container", mutate: func(f *fixture) { f.machineRunning = false }, want: Warn, wantText: "not running", wantFix: "intuneme start"},
		{name: "proxies pass", id: "host.proxies", mutate: func(f *fixture) { f.broker = true }, want: Pass, wantText: "broker"},
		{name: "proxies stopped", id: "host.proxies", mutate: func(f *fixture) { f.broker = true; f.proxyRunning = false }, want: Warn, wantText: "not running", wantFix: "intuneme start"},
		{name: "proxies none", id: "host.proxies", want: Skip, wantText: "no proxy"},
		{name: "udev pass", id: "host.udev", want: Pass, wantText: "udev rules"},
		{name: "udev missing", id: "host.udev", mutate: func(f *fixture) { f.udevVideo = false }, want: Warn, wantText: "not installed", wantFix: "intuneme udev install"},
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
		text   string
	}{
		{name: "headless", mutate: func(f *fixture) { f.wayland = false }, want: Fail},
		{name: "DISPLAY without socket", mutate: func(f *fixture) { f.wayland = false; f.display = ":0" }, want: Fail, text: "X0"},
		{name: "wayland socket", want: Pass},
		{name: "X11 socket", mutate: func(f *fixture) { f.wayland = false; f.x11 = true }, want: Pass},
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
			if tt.text != "" && !strings.Contains(c.Message, tt.text) {
				t.Errorf("message %q does not contain %q", c.Message, tt.text)
			}
		})
	}
}
func TestDoctorConfigStates(t *testing.T) {
	t.Run("leftover rootfs", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		report := f.run()
		c := checkByID(t, report, "host.config")
		if c.Status != Warn || !strings.Contains(c.Message, "leftover rootfs") || !strings.Contains(c.Message, filepath.Join(f.root, "rootfs")) {
			t.Fatalf("check = %+v, want a warn naming the leftover rootfs", c)
		}
		if report.HasFailure() {
			t.Error("a leftover rootfs with no config must not fail the report")
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		f := newFixture(t)
		f.configFile = false
		configPath := filepath.Join(f.root, "config.toml")
		f.deny[configPath] = &os.PathError{Op: "stat", Path: configPath, Err: syscall.EACCES}
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Fail || !strings.Contains(c.Message, "cannot stat") {
			t.Fatalf("check = %+v, want a fail with the stat error", c)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		f := newFixture(t)
		f.configBody = "not toml {{{\n"
		if c := checkByID(t, f.run(), "host.config"); c.Status != Fail {
			t.Fatalf("status = %s, want fail (%q)", c.Status, c.Message)
		}
	})
	t.Run("empty config", func(t *testing.T) {
		f := newFixture(t)
		f.configEmpty = true
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Warn || !strings.Contains(c.Message, "is empty") {
			t.Fatalf("check = %+v, want a warn saying the empty config is not initialized", c)
		}
	})
	t.Run("valid without rootfs", func(t *testing.T) {
		f := newFixture(t)
		f.rootfs = false
		c := checkByID(t, f.run(), "host.config")
		if c.Status != Warn || !strings.Contains(c.Message, "missing") || !strings.Contains(c.Fix, "intuneme init") {
			t.Fatalf("check = %+v, want a warn with the init fix", c)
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
	t.Run("another machine warns", func(t *testing.T) {
		f := newFixture(t)
		f.helperConfigMachine = "othermachine"
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Warn || !strings.Contains(c.Message, "othermachine") {
			t.Fatalf("check = %+v, want a warn naming the other machine", c)
		}
	})
	t.Run("another rootfs warns", func(t *testing.T) {
		f := newFixture(t)
		other := filepath.Join(t.TempDir(), "other-rootfs")
		mkdir(t, other)
		f.helperConfigRootfs = other
		c := checkByID(t, f.run(), "host.helpers")
		if c.Status != Warn || !strings.Contains(c.Message, other) {
			t.Fatalf("check = %+v, want a warn naming the other rootfs", c)
		}
	})
}
func TestDoctorBeforeInit(t *testing.T) {
	f := newFixture(t)
	f.configFile = false
	report := f.run()
	if len(report.Checks) != len(hostCheckIDs) {
		t.Fatalf("got %d checks, want %d", len(report.Checks), len(hostCheckIDs))
	}
	for i, id := range hostCheckIDs {
		if report.Checks[i].ID != id {
			t.Fatalf("check %d is %s, want %s", i, report.Checks[i].ID, id)
		}
	}
	for i := 0; i < 4; i++ {
		if report.Checks[i].Status == Skip {
			t.Errorf("check %s is skip before init; want it to run", report.Checks[i].ID)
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
	if report.Summary.Skip != 6 {
		t.Errorf("summary skip = %d, want 6", report.Summary.Skip)
	}
}
func TestDoctorRunsOnlyReadCommands(t *testing.T) {
	f := newFixture(t)
	report := f.run()
	if report.HasFailure() {
		t.Fatalf("fixture failed: %+v", report.Checks)
	}
	if len(f.runner.attachedCalls) != 0 || len(f.runner.backgroundCalls) != 0 {
		t.Fatalf("doctor ran attached or background commands: %v %v", f.runner.attachedCalls, f.runner.backgroundCalls)
	}
	for _, call := range f.runner.runCalls {
		if call[0] == "sudo" {
			t.Errorf("doctor ran sudo: %v", call)
		} else if call[0] != "machinectl" || len(call) != 3 || call[1] != "show" || call[2] != f.machine {
			t.Errorf("doctor ran a command outside the read list: %v", call)
		}
	}
	if len(f.runner.runCalls) != 1 {
		t.Errorf("doctor ran %d commands, want only the machine state query", len(f.runner.runCalls))
	}
}
