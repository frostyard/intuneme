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
}

func (r *testRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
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
type fakeInfo struct {
	name string
	mode os.FileMode
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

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
	t              *testing.T
	base, root     string
	home, rtdir    string
	uid            int
	machine        string
	cfgState       string // "file" (default), "absent" or "dir"
	cfgBody        string
	openErrs       map[string]error
	openData       []byte // the opened handle's bytes, when they differ from the file
	readErr        error
	rootfsState    string // "dir" (default), "absent" or "file"
	nspawn         bool
	machinectl     bool
	imageTool      bool
	waylandEnv     string
	waylandSock    bool
	defaultWayland bool // wayland-0 exists while WAYLAND_DISPLAY is unset
	display        string
	x11Sock        bool
	x11Sockets     []string // overrides the default X0 name
	audioSock      bool
	pulseSock      bool
	noRuntime      bool
	overrides      map[string]os.FileInfo
	runner         *testRunner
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
		nspawn: true, machinectl: true, imageTool: true,
		waylandEnv: "wayland-0", waylandSock: true, audioSock: true,
		openErrs: make(map[string]error), overrides: make(map[string]os.FileInfo),
		runner: &testRunner{available: map[string]bool{}},
	}
	return f
}
func (f *fixture) rootfsPath() string { return filepath.Join(f.root, "rootfs") }
func (f *fixture) configPath() string { return filepath.Join(f.root, "config.toml") }
func (f *fixture) x11Dir() string     { return filepath.Join(f.base, "x11") }

// apply creates the tree, replaces the package seams and returns the options.
func (f *fixture) apply() Options {
	mkdir(f.t, f.root, f.home, f.rtdir, f.x11Dir())
	switch f.rootfsState {
	case "absent":
	case "file":
		write(f.t, f.rootfsPath(), "not a directory", 0o644)
	default:
		mkdir(f.t, f.rootfsPath())
	}
	switch f.cfgState {
	case "dir":
		mkdir(f.t, f.configPath())
	case "absent":
	default:
		body := f.cfgBody
		if body == "" {
			body = fmt.Sprintf("machine_name = %q\nrootfs_path = %q\nhost_uid = %d\nhost_user = %q\n",
				f.machine, f.rootfsPath(), f.uid, "tester")
		}
		write(f.t, f.configPath(), body, 0o644)
	}
	swap(f.t, &x11SocketDir, f.x11Dir())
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
	return Options{
		Root: f.root, Runner: f.runner,
		Stat: func(path string) (os.FileInfo, error) {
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
		ProxyStatus: func(string) (ProxyState, string) { return ProxyRunning, "" },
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
	report := f.run()
	raw, err := json.Marshal(report)
	must(t, err)
	var top map[string]json.RawMessage
	must(t, json.Unmarshal(raw, &top))
	if got := strings.Join(sortedKeys(top), ","); got != "checks,summary" {
		t.Fatalf("report keys = %v, want exactly checks and summary", sortedKeys(top))
	}
	// The order oracle is written out here, never read from the package.
	wantIDs := []string{"host.nspawn", "host.image-tool", "host.display", "host.audio", "host.config"}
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
	for _, status := range []Status{Pass, Warn, Fail} {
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
	report := f.run()
	for _, c := range report.Checks {
		if c.Status != Pass {
			t.Fatalf("fixture did not reach a pass: %+v", report.Checks)
		}
	}
	// The first 5 checks query installed tools only; nothing is run.
	for _, call := range f.runner.calls {
		t.Errorf("doctor ran a command: %v", call)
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
}
