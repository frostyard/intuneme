package cmd

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/broker"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/frostyard/intuneme/internal/problemrec/problemrectest"
	"github.com/godbus/dbus/v5"
)

// The child modes of TestMain: one owns a bus name on a test bus, the other
// only stays alive with the command line a test gives it.
const (
	envDoctorBusOwner  = "INTUNEME_TEST_DOCTOR_BUS_OWNER"
	envDoctorIdleChild = "INTUNEME_TEST_DOCTOR_IDLE_CHILD"
)

// ownDoctorTestBusName connects to the test bus and owns the broker's name
// until the test kills the process.
func ownDoctorTestBusName(addr string) int {
	conn, err := dbus.Connect(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.RequestName(broker.BusName, dbus.NameFlagDoNotQueue); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("ready")
	time.Sleep(time.Minute)
	return 0
}

// runDoctor runs the doctor command the way the CLI does and returns its
// stdout, stderr and error. The globals it touches are restored.
func runDoctor(t *testing.T, output, root string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	prevOut, prevErr := clix.Stdout, clix.Stderr
	prevRep, prevJSON, prevRoot, prevOutput := rep, clix.JSONOutput, rootDir, doctorOutput
	clix.Stdout, clix.Stderr = &stdout, &stderr
	clix.JSONOutput = false
	rep = clix.NewReporter()
	rootDir, doctorOutput = root, output
	t.Cleanup(func() {
		clix.Stdout, clix.Stderr = prevOut, prevErr
		rep, clix.JSONOutput, rootDir, doctorOutput = prevRep, prevJSON, prevRoot, prevOutput
	})
	err := doctorCmd.RunE(doctorCmd, nil)
	return stdout.String(), stderr.String(), err
}

// doctorFixture makes an initialized data root (an empty config.toml means
// every default) with its rootfs, and a temporary home, runtime and state.
func doctorFixture(t *testing.T, initialized bool) (root, home, runtime string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "data")
	home = filepath.Join(base, "home")
	runtime = filepath.Join(base, "run")
	for _, dir := range []string{root, home, runtime} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if initialized {
		if err := os.MkdirAll(filepath.Join(root, "rootfs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "config.toml"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	return root, home, runtime
}

// waylandSocket serves a Wayland socket in the runtime directory.
func waylandSocket(t *testing.T, runtime string) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(runtime, "wayland-0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
}

type doctorReport struct {
	Checks  []map[string]json.RawMessage `json:"checks"`
	Summary map[string]int               `json:"summary"`
}

// decodeDoctorJSON parses the command's JSON output and fails on extra
// top-level keys.
func decodeDoctorJSON(t *testing.T, data string) doctorReport {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &top); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, data)
	}
	for _, key := range []string{"checks", "summary"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("JSON lacks %q: %s", key, data)
		}
	}
	if len(top) != 2 {
		t.Fatalf("JSON has keys %v, want checks and summary", maps(t, top))
	}
	var report doctorReport
	if err := json.Unmarshal([]byte(data), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	return report
}

func maps(t *testing.T, raw map[string]json.RawMessage) []string {
	t.Helper()
	var keys []string
	for key := range raw {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestDoctorJSONShape(t *testing.T) {
	root, _, runtime := doctorFixture(t, true)
	waylandSocket(t, runtime)
	stdout, _, err := runDoctor(t, "json", root)
	if err != nil && !errors.Is(err, errDoctorChecksFailed) {
		t.Fatalf("doctor: %v", err)
	}
	report := decodeDoctorJSON(t, stdout)

	wantIDs := []string{
		"host.nspawn", "host.image-tool", "host.display", "host.audio", "host.config",
		"host.rootfs", "host.helpers", "host.polkit", "host.container", "host.proxies", "host.udev",
	}
	if len(report.Checks) != len(wantIDs) {
		t.Fatalf("got %d checks, want %d", len(report.Checks), len(wantIDs))
	}
	counts := map[string]int{"pass": 0, "warn": 0, "fail": 0, "skip": 0}
	for i, check := range report.Checks {
		var status string
		if err := json.Unmarshal(check["status"], &status); err != nil {
			t.Fatalf("check %d has no status: %v", i, err)
		}
		var id string
		if err := json.Unmarshal(check["id"], &id); err != nil {
			t.Fatalf("check %d has no id: %v", i, err)
		}
		if id != wantIDs[i] {
			t.Errorf("check %d is %s, want %s", i, id, wantIDs[i])
		}
		want := []string{"id", "message", "status"}
		if status != "pass" {
			want = []string{"fix", "id", "message", "status"}
		}
		if got := maps(t, check); !slices.Equal(got, want) {
			t.Errorf("%s (%s) has keys %v, want %v", id, status, got, want)
		}
		if status != "pass" {
			var fix string
			_ = json.Unmarshal(check["fix"], &fix)
			if fix == "" {
				t.Errorf("%s (%s) has an empty fix", id, status)
			}
		}
		counts[status]++
	}
	if keys := markers(report.Summary); !slices.Equal(keys, []string{"fail", "pass", "skip", "warn"}) {
		t.Fatalf("summary has keys %v, want the 4 counts", keys)
	}
	for status, want := range counts {
		if report.Summary[status] != want {
			t.Errorf("summary %s = %d, want %d", status, report.Summary[status], want)
		}
	}
}

// markers returns sorted summary keys, for a readable message.
func markers(summary map[string]int) []string {
	var keys []string
	for key := range summary {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestDoctorExitStatus(t *testing.T) {
	root, _, _ := doctorFixture(t, false)
	previous := doctorRun
	t.Cleanup(func() { doctorRun = previous })

	doctorRun = func(doctor.Options) doctor.Report {
		return doctor.Report{Checks: []doctor.Check{
			{ID: "host.display", Status: doctor.Fail, Message: "no graphical session", Fix: "log in"},
			{ID: "host.rootfs", Status: doctor.Warn, Message: "rootfs mode is wrong", Fix: "intuneme start"},
		}}
	}
	if _, _, err := runDoctor(t, "text", root); !errors.Is(err, errDoctorChecksFailed) {
		t.Errorf("a failed check returned %v, want errDoctorChecksFailed", err)
	}

	doctorRun = func(doctor.Options) doctor.Report {
		return doctor.Report{Checks: []doctor.Check{
			{ID: "host.config", Status: doctor.Warn, Message: "not initialized", Fix: "intuneme init"},
			{ID: "host.rootfs", Status: doctor.Skip, Message: "skipped: host.config did not pass", Fix: "intuneme init"},
		}}
	}
	_, stderr, err := runDoctor(t, "text", root)
	if err != nil {
		t.Errorf("warns and skips returned %v, want nil", err)
	}
	for _, want := range []string{"warn host.config: not initialized", "  fix: intuneme init", "skip host.rootfs:"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("text output lacks %q:\n%s", want, stderr)
		}
	}
}

// fileState is one file's identity in the no-write check.
type fileState struct {
	hash  string
	mode  fs.FileMode
	size  int64
	mtime time.Time
}

func snapshot(t *testing.T, base string, sentinel time.Time) map[string]fileState {
	t.Helper()
	files := map[string]fileState{}
	err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !sentinel.IsZero() {
			if err := os.Chtimes(path, sentinel, sentinel); err != nil {
				return err
			}
			if info, err = os.Stat(path); err != nil {
				return err
			}
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		hash := ""
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			hash = hex.EncodeToString(sum[:])
		}
		files[rel] = fileState{hash: hash, mode: info.Mode(), size: info.Size(), mtime: info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestDoctorWritesNoFile(t *testing.T) {
	sentinel := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	for _, initialized := range []bool{true, false} {
		name := "empty"
		if initialized {
			name = "initialized"
		}
		t.Run(name, func(t *testing.T) {
			root, home, runtime := doctorFixture(t, initialized)
			for _, path := range []string{filepath.Join(home, "keep"), filepath.Join(runtime, "keep"), filepath.Join(root, "keep")} {
				if err := os.WriteFile(path, []byte("sentinel\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			base := filepath.Dir(root)
			before := snapshot(t, base, sentinel)
			if _, _, err := runDoctor(t, "text", root); err != nil && !errors.Is(err, errDoctorChecksFailed) {
				t.Fatalf("doctor: %v", err)
			}
			after := snapshot(t, base, time.Time{})
			if len(before) != len(after) {
				t.Fatalf("run changed the file count: %d before, %d after", len(before), len(after))
			}
			for rel, want := range before {
				got, ok := after[rel]
				if !ok {
					t.Errorf("%s disappeared", rel)
					continue
				}
				if got != want {
					t.Errorf("%s changed: %+v, want %+v", rel, got, want)
				}
			}
		})
	}
}

func TestDoctorUsesTheSelectedRoot(t *testing.T) {
	base := t.TempDir()
	root, home, runtime := filepath.Join(base, "data"), filepath.Join(base, "home"), filepath.Join(base, "run")
	rootfs := filepath.Join(base, "rootfs-of-the-selected-root")
	for _, dir := range []string{root, home, runtime, rootfs} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(root, "config.toml")
	content := fmt.Sprintf("rootfs_path = %q\n", rootfs)
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")

	stdout, _, err := runDoctor(t, "json", root)
	if err != nil && !errors.Is(err, errDoctorChecksFailed) {
		t.Fatalf("doctor: %v", err)
	}
	for _, check := range decodeDoctorJSON(t, stdout).Checks {
		var id, status, message string
		_ = json.Unmarshal(check["id"], &id)
		_ = json.Unmarshal(check["status"], &status)
		_ = json.Unmarshal(check["message"], &message)
		if id != "host.config" {
			continue
		}
		if status != "pass" {
			t.Fatalf("host.config is %s: %s", status, message)
		}
		if !strings.Contains(message, rootfs) {
			t.Errorf("host.config message %q does not name %s", message, rootfs)
		}
		return
	}
	t.Fatal("the report has no host.config check")
}

func TestDoctorRecordsNoProblem(t *testing.T) {
	socket := problemrectest.Use(t, "0.21.0")
	t.Cleanup(func() { problemrectest.Use(t, "0.21.0") })
	root, _, _ := doctorFixture(t, false)
	if _, _, err := runDoctor(t, "text", root); err != nil && !errors.Is(err, errDoctorChecksFailed) {
		t.Fatalf("doctor: %v", err)
	}
	socket.ExpectNone(200 * time.Millisecond)
}

// startIdleProcess starts exe with argv as its whole command line and keeps it
// alive in a child mode. Each env entry replaces an inherited value of its key.
func startIdleProcess(t *testing.T, exe string, argv []string, env ...string) *exec.Cmd {
	t.Helper()
	child := exec.Command(exe)
	child.Args = argv
	child.Env = append(os.Environ(), envDoctorIdleChild+"=1")
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		kept := child.Env[:0]
		for _, existing := range child.Env {
			if k, _, _ := strings.Cut(existing, "="); k != key {
				kept = append(kept, existing)
			}
		}
		child.Env = append(kept, entry)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	})
	waitForCommandLine(t, child.Process.Pid)
	return child
}

// waitForCommandLine waits until the child has exec'd: /proc/<pid>/cmdline is
// empty for a moment during execve.
func waitForCommandLine(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline")); err == nil && len(data) > 1 {
			return
		}
	}
	t.Fatalf("PID %d never showed a command line", pid)
}

func writeProxyPID(t *testing.T, root, name string, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name+".pid"), []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProxyStatusChecksTheProcess(t *testing.T) {
	t.Run("a foreign process", func(t *testing.T) {
		root := t.TempDir()
		stranger := startIdleProcess(t, "sleep", []string{"sleep", "30"})
		writeProxyPID(t, root, "notify-proxy", stranger.Process.Pid)
		if state, detail := doctorProxyStatus(root)(doctor.ProxyNotify); state != doctor.ProxyStopped {
			t.Errorf("a PID file for a foreign process is %s (%s), want stopped", state, detail)
		}
	})

	t.Run("an intuneme-prefixed impostor", func(t *testing.T) {
		root := t.TempDir()
		impostor := filepath.Join(t.TempDir(), "intuneme-helper")
		data, err := os.ReadFile(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(impostor, data, 0o755); err != nil {
			t.Fatal(err)
		}
		child := startIdleProcess(t, impostor, []string{impostor, "notify-proxy", "--root", root})
		writeProxyPID(t, root, "notify-proxy", child.Process.Pid)
		if state, detail := doctorProxyStatus(root)(doctor.ProxyNotify); state != doctor.ProxyStopped {
			t.Errorf("an impostor named intuneme-helper is %s (%s), want stopped", state, detail)
		}
	})

	t.Run("the proxy's own process", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(t.TempDir(), "intuneme")
		if err := os.Symlink(os.Args[0], link); err != nil {
			t.Fatal(err)
		}
		proxy := startIdleProcess(t, link, []string{link, "-test.run=^$", "notify-proxy", "--", "--root", root})
		writeProxyPID(t, root, "notify-proxy", proxy.Process.Pid)
		if state, detail := doctorProxyStatus(root)(doctor.ProxyNotify); state != doctor.ProxyRunning {
			t.Errorf("an intuneme symlink of this executable is %s (%s), want running", state, detail)
		}
	})

	t.Run("a default root from the proxy's HOME", func(t *testing.T) {
		doctorHome := t.TempDir()
		t.Setenv("HOME", doctorHome)
		root := filepath.Join(doctorHome, ".local", "share", "intuneme")
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		proxyHome := t.TempDir()
		proxy := startIdleProcess(t, os.Args[0], []string{"intuneme", "-test.run=^$", "notify-proxy"}, "HOME="+proxyHome)
		writeProxyPID(t, root, "notify-proxy", proxy.Process.Pid)
		state, detail := doctorProxyStatus(root)(doctor.ProxyNotify)
		if state != doctor.ProxyStopped {
			t.Errorf("a proxy with HOME %s is %s (%s), want stopped for root %s", proxyHome, state, detail, root)
		}
		want := filepath.Join(proxyHome, ".local", "share", "intuneme")
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q does not name the proxy's default root %s", detail, want)
		}
	})
}

// testBusAt starts a private session bus daemon on socket and returns it.
func testBusAt(t *testing.T, socket string) string {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skipf("dbus-daemon is not installed: %v", err)
	}
	daemon := exec.Command("dbus-daemon", "--session", "--nofork", "--nopidfile", "--address=unix:path="+socket)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		_, _ = daemon.Process.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("unix", socket); err == nil {
			_ = conn.Close()
			return socket
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("dbus-daemon did not listen on %s", socket)
	return ""
}

func TestBrokerStatusNeverStartsABus(t *testing.T) {
	previous := doctorBusTimeout
	doctorBusTimeout = 200 * time.Millisecond
	t.Cleanup(func() { doctorBusTimeout = previous })

	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "dbus-launch-ran")
	script := "#!/bin/sh\ntouch " + marker + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "dbus-launch"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	port := tcp.Addr().(*net.TCPAddr).Port

	missing, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	for _, tc := range []struct{ name, address string }{
		{"unset", ""},
		{"a tcp transport", fmt.Sprintf("tcp:host=127.0.0.1,port=%d", port)},
		{"a list", fmt.Sprintf("unix:path=%s/missing;tcp:host=127.0.0.1,port=%d", missing, port)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", tc.address)
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(runDir, strings.ReplaceAll(tc.name, " ", "-")))
			state, detail := doctorBrokerState(root)
			if state != doctor.ProxyUnknown {
				t.Errorf("broker is %s (%s), want unknown", state, detail)
			}
			if strings.Contains(detail, "tcp:") || strings.Contains(detail, "host=") {
				t.Errorf("detail %q exposes the rejected address", detail)
			}
			assertNoTCPConnection(t, tcp)
		})
	}

	t.Run("a served unix socket is used", func(t *testing.T) {
		socket := filepath.Join(t.TempDir(), "bus")
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
		if state, detail := doctorBrokerState(root); state != doctor.ProxyUnknown {
			t.Errorf("broker is %s (%s), want unknown without a bus", state, detail)
		}
		if err := listener.(*net.UnixListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		conn, err := listener.Accept()
		if err != nil {
			t.Fatalf("the served socket saw no connection: %v", err)
		}
		_ = conn.Close()
	})

	if _, err := os.Stat(marker); err == nil {
		t.Error("the fake dbus-launch ran")
	}
}

func assertNoTCPConnection(t *testing.T, listener net.Listener) {
	t.Helper()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("the tcp listener accepted a connection")
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("accept: %v", err)
	}
}

// TestBusAddressIsOneUnixPath pins the socket path doctor hands to its direct
// dial: exactly one unix:path= entry, decoded by godbus's own decoder, or the
// runtime directory socket. Nothing here dials.
func TestBusAddressIsOneUnixPath(t *testing.T) {
	t.Run("one escaped entry is the dial path", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "bu;s,c=d%e")
		escaped := dbus.EscapeBusAddressValue(want)
		if decoded, err := dbus.UnescapeBusAddressValue(escaped); err != nil || decoded != want {
			t.Fatalf("godbus roundtrip of %q: %q, %v", escaped, decoded, err)
		}
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+escaped)
		if got, reason := sessionBusSocket(); reason != "" || got != want {
			t.Errorf("dial path is %q (%s), want %q", got, reason, want)
		}
	})

	t.Run("other addresses are not one unix path", func(t *testing.T) {
		for _, addr := range []string{
			"unix:path=/a;unix:path=/b",
			"unix:path=/a,guid=1",
			"unix:abstract=/a",
			"tcp:host=127.0.0.1,port=1",
			"unix:path=relative",
			"unix:path=",
		} {
			if path, ok := oneUnixBusPath(addr); ok {
				t.Errorf("%q is the dial path %q, want rejected", addr, path)
			}
		}
	})

	t.Run("the runtime directory socket", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "run;x,y=z%w")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", filepath.Join(dir, "bus"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		t.Setenv("XDG_RUNTIME_DIR", dir)
		if got, reason := sessionBusSocket(); reason != "" || got != filepath.Join(dir, "bus") {
			t.Errorf("dial path is %q (%s), want the runtime socket", got, reason)
		}
	})

	t.Run("an invalid address falls back to the runtime socket", func(t *testing.T) {
		runtimeDir := t.TempDir()
		socket := testBusAt(t, filepath.Join(runtimeDir, "bus"))
		tcp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tcp.Close() })
		port := tcp.Addr().(*net.TCPAddr).Port
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", fmt.Sprintf("tcp:host=127.0.0.1,port=%d", port))
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		state, detail := doctorBrokerState(t.TempDir())
		if state != doctor.ProxyStopped || !strings.Contains(detail, socket) {
			t.Errorf("broker is %s (%s), want stopped on %s", state, detail, socket)
		}
		if strings.Contains(detail, "tcp:") || strings.Contains(detail, "host=") {
			t.Errorf("detail %q exposes the rejected address", detail)
		}
		assertNoTCPConnection(t, tcp)
	})
}

func TestBrokerOwnerForAnotherRootIsNotThisRoot(t *testing.T) {
	socket := testBusAt(t, filepath.Join(t.TempDir(), "bus"))
	otherRoot := filepath.Join(t.TempDir(), "another-root")

	child := exec.Command(os.Args[0], "-test.run=^$")
	child.Args = []string{"intuneme", "-test.run=^$", "broker-proxy", "--", "--root", otherRoot}
	child.Env = append(os.Environ(), envDoctorBusOwner+"=unix:path="+socket)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = io.Discard
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	})
	ready := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err == nil {
			ready <- strings.TrimSpace(line)
		}
	}()
	select {
	case line := <-ready:
		if line != "ready" {
			t.Fatalf("bus owner printed %q, want ready", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the bus owner did not take the broker name")
	}

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
	state, detail := doctorBrokerState(t.TempDir())
	if state == doctor.ProxyRunning {
		t.Errorf("a broker for another root is running: %s", detail)
	}
	if !strings.Contains(detail, otherRoot) {
		t.Errorf("detail %q does not name the other root %s", detail, otherRoot)
	}
}
