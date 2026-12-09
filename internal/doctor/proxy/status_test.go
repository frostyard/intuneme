package proxy

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostyard/intuneme/internal/broker"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/godbus/dbus/v5"
)

// The child modes of TestMain: one owns a bus name on a test bus, the other
// only stays alive with the command line a test gives it.
const (
	envBusOwner  = "INTUNEME_TEST_DOCTOR_BUS_OWNER"
	envIdleChild = "INTUNEME_TEST_DOCTOR_IDLE_CHILD"
)

func TestMain(m *testing.M) {
	if addr := os.Getenv(envBusOwner); addr != "" {
		os.Exit(ownBusName(addr))
	}
	if os.Getenv(envIdleChild) != "" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ownBusName connects to the test bus and owns the broker's name until the
// test kills the process.
func ownBusName(addr string) int {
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

// startIdleProcess starts exe with argv as its whole command line and keeps it
// alive in a child mode. Each env entry replaces an inherited value of its key.
func startIdleProcess(t *testing.T, exe string, argv []string, env ...string) *exec.Cmd {
	t.Helper()
	child := exec.Command(exe)
	child.Args = argv
	child.Env = append(os.Environ(), envIdleChild+"=1")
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

// proxyCommandLine is the command line of a proxy for root, run from this test
// binary, which is the executable a proxy has in these tests.
func proxyCommandLine(subcommand, root string) []string {
	return []string{os.Args[0], "-test.run=^$", subcommand, "--", "--root", root}
}

func writeProxyPID(t *testing.T, root, name string, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name+".pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownProxy is a live process whose command line is the proxy subcommand for
// root, as "intuneme start" leaves one.
func ownProxy(t *testing.T, root, subcommand string) *exec.Cmd {
	t.Helper()
	return startIdleProcess(t, os.Args[0], proxyCommandLine(subcommand, root))
}

// finishedPID is the PID of a process that has already exited and been reaped.
func finishedPID(t *testing.T) int {
	t.Helper()
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Skipf("cannot run true: %v", err)
	}
	return child.Process.Pid
}

func TestProxyStatusChecksTheProcess(t *testing.T) {
	t.Run("a foreign process", func(t *testing.T) {
		root := t.TempDir()
		stranger := startIdleProcess(t, "sleep", []string{"sleep", "30"})
		writeProxyPID(t, root, "notify-proxy", stranger.Process.Pid)
		if state, detail := Status(root)(doctor.ProxyNotify); state != doctor.ProxyStopped {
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
		if state, detail := Status(root)(doctor.ProxyNotify); state != doctor.ProxyStopped {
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
		if state, detail := Status(root)(doctor.ProxyNotify); state != doctor.ProxyRunning {
			t.Errorf("an intuneme symlink of this executable is %s (%s), want running", state, detail)
		}
	})

	// B4: the other proxy's subcommand never counts for this proxy, each way.
	t.Run("the other proxy's subcommand", func(t *testing.T) {
		for _, tc := range []struct{ proxy, subcommand, asked string }{
			{"notify", "screencast-proxy", doctor.ProxyNotify},
			{"screencast", "notify-proxy", doctor.ProxyScreencast},
		} {
			t.Run(tc.proxy, func(t *testing.T) {
				root := t.TempDir()
				other := ownProxy(t, root, tc.subcommand)
				writeProxyPID(t, root, tc.proxy+"-proxy", other.Process.Pid)
				if state, detail := Status(root)(tc.asked); state != doctor.ProxyStopped {
					t.Errorf("a PID file naming %s is %s (%s) for %s, want stopped", tc.subcommand, state, detail, tc.asked)
				}
			})
		}
	})

	t.Run("a proxy for another root", func(t *testing.T) {
		root := t.TempDir()
		otherRoot := filepath.Join(t.TempDir(), "other-root")
		other := ownProxy(t, otherRoot, "notify-proxy")
		writeProxyPID(t, root, "notify-proxy", other.Process.Pid)
		if state, detail := Status(root)(doctor.ProxyNotify); state != doctor.ProxyStopped {
			t.Errorf("a proxy for %s is %s (%s) for %s, want stopped", otherRoot, state, detail, root)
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
		state, detail := Status(root)(doctor.ProxyNotify)
		if state != doctor.ProxyStopped {
			t.Errorf("a proxy with HOME %s is %s (%s), want stopped for root %s", proxyHome, state, detail, root)
		}
		want := filepath.Join(proxyHome, ".local", "share", "intuneme")
		if !strings.Contains(detail, want) {
			t.Errorf("detail %q does not name the proxy's default root %s", detail, want)
		}
	})

	t.Run("no PID file", func(t *testing.T) {
		if state, detail := Status(t.TempDir())(doctor.ProxyNotify); state != doctor.ProxyStopped || detail != "no PID file" {
			t.Errorf("a proxy with no PID file is %s (%s), want stopped with no PID file", state, detail)
		}
	})

	// B9: only a genuinely absent file is "no PID file".
	t.Run("a PID file that cannot be read", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "notify-proxy.pid"), 0o755); err != nil {
			t.Fatal(err)
		}
		state, detail := Status(root)(doctor.ProxyNotify)
		if state != doctor.ProxyUnknown {
			t.Errorf("an unreadable PID file is %s (%s), want unknown", state, detail)
		}
		if !strings.Contains(detail, "cannot read the PID file") {
			t.Errorf("detail %q does not say the PID file could not be read", detail)
		}
	})

	t.Run("malformed PID files", func(t *testing.T) {
		for _, content := range []string{"", "abc", "0", "-1", "12 34\n"} {
			t.Run(fmt.Sprintf("%q", content), func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "notify-proxy.pid"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				state, detail := Status(root)(doctor.ProxyNotify)
				if state != doctor.ProxyUnknown {
					t.Errorf("a PID file holding %q is %s (%s), want unknown", content, state, detail)
				}
				if !strings.Contains(detail, "does not hold exactly 1 positive number") {
					t.Errorf("detail %q does not say the file holds no PID", detail)
				}
			})
		}
	})
}

// fileState is 1 file before and after an adapter answer: a rewrite of the same
// bytes changes the mtime, and a rewrite of other bytes any of the rest.
type fileState struct {
	hash  string
	mode  os.FileMode
	size  int64
	mtime time.Time
}

func readFileState(t *testing.T, path string) fileState {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the file %s is gone: %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("the file %s is gone: %v", path, err)
	}
	sum := sha256.Sum256(data)
	return fileState{
		hash:  hex.EncodeToString(sum[:]),
		mode:  info.Mode().Perm(),
		size:  info.Size(),
		mtime: info.ModTime(),
	}
}

// TestProxyStatusWritesNoFile is the adapter's side of the no-write contract:
// every kind of PID file, for every proxy, is still in place after the
// adapter's answers, with the same content hash, mode, size and mtime.
func TestProxyStatusWritesNoFile(t *testing.T) {
	sentinel := time.Date(2023, 1, 2, 3, 4, 5, 0, time.UTC)
	noBus := t.TempDir() // no session bus socket inside
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", noBus)

	for _, tc := range []struct{ proxy string }{
		{doctor.ProxyBroker},
		{doctor.ProxyNotify},
		{doctor.ProxyScreencast},
	} {
		t.Run(tc.proxy, func(t *testing.T) {
			subcommand := tc.proxy + "-proxy"
			kinds := []struct{ name, content string }{
				{"its own process", ""},
				{"a foreign process", strconv.Itoa(startIdleProcess(t, "sleep", []string{"sleep", "30"}).Process.Pid) + "\n"},
				{"no live process", strconv.Itoa(finishedPID(t)) + "\n"},
				{"malformed", "not-a-pid\n"},
			}
			for _, kind := range kinds {
				t.Run(kind.name, func(t *testing.T) {
					root := t.TempDir()
					content := kind.content
					if content == "" {
						content = strconv.Itoa(ownProxy(t, root, subcommand).Process.Pid) + "\n"
					}
					path := filepath.Join(root, subcommand+".pid")
					if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, sentinel, sentinel); err != nil {
						t.Fatal(err)
					}
					before := readFileState(t, path)
					_, _ = Status(root)(tc.proxy)
					after := readFileState(t, path)
					if after.hash != before.hash || after.mode != before.mode || after.size != before.size || !after.mtime.Equal(before.mtime) {
						t.Errorf("the PID file changed: before %+v, after %+v", before, after)
					}
				})
			}
		})
	}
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
	previous := busTimeout
	busTimeout = 200 * time.Millisecond
	t.Cleanup(func() { busTimeout = previous })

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
			state, detail := brokerState(root)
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
		if state, detail := brokerState(root); state != doctor.ProxyUnknown {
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

// recordDial replaces the dial seam and returns the paths that reach it, so a
// test sees the production dial boundary without dialing anything.
func recordDial(t *testing.T) *[]string {
	t.Helper()
	var dialed []string
	previous := dialBus
	dialBus = func(path string) (*dbus.Conn, error) {
		dialed = append(dialed, path)
		return nil, errors.New("test: the dial seam is replaced")
	}
	t.Cleanup(func() { dialBus = previous })
	return &dialed
}

// TestBusAddressIsOneUnixPath pins the socket path the adapter's direct dial
// receives: exactly one unix:path= entry, decoded by godbus's own decoder, or
// the runtime directory socket. Nothing here dials.
func TestBusAddressIsOneUnixPath(t *testing.T) {
	t.Run("one escaped entry is the dial path", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "bu;s,c=d%e")
		escaped := dbus.EscapeBusAddressValue(want)
		if decoded, err := dbus.UnescapeBusAddressValue(escaped); err != nil || decoded != want {
			t.Fatalf("godbus roundtrip of %q: %q, %v", escaped, decoded, err)
		}
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+escaped)
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		dialed := recordDial(t)
		if state, detail := Status(t.TempDir())(doctor.ProxyBroker); state != doctor.ProxyUnknown {
			t.Errorf("broker is %s (%s), want unknown without a bus", state, detail)
		}
		if !slices.Equal(*dialed, []string{want}) {
			t.Errorf("the dial received %q, want exactly %q", *dialed, want)
		}
	})

	t.Run("other addresses are not one unix path", func(t *testing.T) {
		for _, addr := range []string{
			"unix:path=/a;unix:path=/b",
			"unix:path=/a,guid=1",
			"unix:abstract=/a",
			"tcp:path=/a",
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
		dialed := recordDial(t)
		if state, detail := Status(t.TempDir())(doctor.ProxyBroker); state != doctor.ProxyUnknown {
			t.Errorf("broker is %s (%s), want unknown without a bus", state, detail)
		}
		want := filepath.Join(dir, "bus")
		if !slices.Equal(*dialed, []string{want}) {
			t.Errorf("the dial received %q, want exactly %q", *dialed, want)
		}
	})

	t.Run("an invalid address falls back to the runtime socket", func(t *testing.T) {
		runtimeDir := t.TempDir()
		listener, err := net.Listen("unix", filepath.Join(runtimeDir, "bus"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "tcp:host=127.0.0.1,port=1")
		t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
		dialed := recordDial(t)
		if state, detail := Status(t.TempDir())(doctor.ProxyBroker); state != doctor.ProxyUnknown {
			t.Errorf("broker is %s (%s), want unknown without a bus", state, detail)
		}
		want := filepath.Join(runtimeDir, "bus")
		if !slices.Equal(*dialed, []string{want}) {
			t.Errorf("the dial received %q, want exactly the runtime socket %q", *dialed, want)
		}
	})
}

// startBusOwner starts this test binary owning the broker's name on the test
// bus, with the command line a broker proxy for root has, and waits until it
// owns it.
func startBusOwner(t *testing.T, socket, root string) *exec.Cmd {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^$")
	child.Args = []string{"intuneme", "-test.run=^$", "broker-proxy", "--", "--root", root}
	child.Env = append(os.Environ(), envBusOwner+"=unix:path="+socket)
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
	return child
}

func TestBrokerOwnerForAnotherRootIsNotThisRoot(t *testing.T) {
	socket := testBusAt(t, filepath.Join(t.TempDir(), "bus"))
	otherRoot := filepath.Join(t.TempDir(), "another-root")
	startBusOwner(t, socket, otherRoot)

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
	state, detail := Status(t.TempDir())(doctor.ProxyBroker)
	if state == doctor.ProxyRunning {
		t.Errorf("a broker for another root is running: %s", detail)
	}
	if !strings.Contains(detail, otherRoot) {
		t.Errorf("detail %q does not name the other root %s", detail, otherRoot)
	}
}

// TestBrokerStatusFromPIDFile tests the broker's PID-file path through Status
// with no bus reachable: only a verified process of this root is running, and a
// damaged PID file is never read as stopped.
func TestBrokerStatusFromPIDFile(t *testing.T) {
	noBus := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", noBus)
	const busUnavailable = "is not a session bus socket"

	t.Run("a broker for this root", func(t *testing.T) {
		root := t.TempDir()
		proxy := ownProxy(t, root, "broker-proxy")
		writeProxyPID(t, root, "broker-proxy", proxy.Process.Pid)
		dialed := recordDial(t)
		state, detail := Status(root)(doctor.ProxyBroker)
		if state != doctor.ProxyRunning || detail != fmt.Sprintf("PID %d", proxy.Process.Pid) {
			t.Errorf("broker is %s (%s), want running for PID %d", state, detail, proxy.Process.Pid)
		}
		if len(*dialed) != 0 {
			t.Errorf("a running broker dialed %q, want no bus", *dialed)
		}
	})

	t.Run("a foreign process", func(t *testing.T) {
		root := t.TempDir()
		stranger := startIdleProcess(t, "sleep", []string{"sleep", "30"})
		writeProxyPID(t, root, "broker-proxy", stranger.Process.Pid)
		if state, detail := Status(root)(doctor.ProxyBroker); state != doctor.ProxyUnknown || !strings.Contains(detail, busUnavailable) {
			t.Errorf("broker is %s (%s), want unknown for the unavailable bus", state, detail)
		}
	})

	t.Run("no live process", func(t *testing.T) {
		root := t.TempDir()
		writeProxyPID(t, root, "broker-proxy", finishedPID(t))
		if state, detail := Status(root)(doctor.ProxyBroker); state != doctor.ProxyUnknown || !strings.Contains(detail, busUnavailable) {
			t.Errorf("broker is %s (%s), want unknown for the unavailable bus", state, detail)
		}
	})

	t.Run("another proxy's subcommand", func(t *testing.T) {
		root := t.TempDir()
		other := ownProxy(t, root, "notify-proxy")
		writeProxyPID(t, root, "broker-proxy", other.Process.Pid)
		if state, detail := Status(root)(doctor.ProxyBroker); state != doctor.ProxyUnknown || !strings.Contains(detail, busUnavailable) {
			t.Errorf("broker is %s (%s), want unknown for the unavailable bus", state, detail)
		}
	})

	t.Run("a damaged PID file", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "broker-proxy.pid"), []byte("not-a-pid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		state, detail := Status(root)(doctor.ProxyBroker)
		if state != doctor.ProxyUnknown || !strings.Contains(detail, "does not hold exactly 1 positive number") || !strings.Contains(detail, busUnavailable) {
			t.Errorf("broker is %s (%s), want unknown with both reasons", state, detail)
		}
	})

	t.Run("an unreadable PID file", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "broker-proxy.pid"), 0o755); err != nil {
			t.Fatal(err)
		}
		state, detail := Status(root)(doctor.ProxyBroker)
		if state != doctor.ProxyUnknown || !strings.Contains(detail, "cannot read the PID file") || !strings.Contains(detail, busUnavailable) {
			t.Errorf("broker is %s (%s), want unknown with both reasons", state, detail)
		}
	})
}

// TestBrokerStatusOnTheSessionBus tests each bus outcome through Status on a
// private bus: a verified owner for this root is running, and no owner is
// stopped only while the PID file is absent or healthy.
func TestBrokerStatusOnTheSessionBus(t *testing.T) {
	t.Run("an owner for this root", func(t *testing.T) {
		socket := testBusAt(t, filepath.Join(t.TempDir(), "bus"))
		root := t.TempDir()
		startBusOwner(t, socket, root)
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
		state, detail := Status(root)(doctor.ProxyBroker)
		if state != doctor.ProxyRunning || !strings.Contains(detail, "D-Bus activated") {
			t.Errorf("broker is %s (%s), want running through D-Bus activation", state, detail)
		}
	})

	t.Run("no owner", func(t *testing.T) {
		socket := testBusAt(t, filepath.Join(t.TempDir(), "bus"))
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
		state, detail := Status(t.TempDir())(doctor.ProxyBroker)
		if state != doctor.ProxyStopped || !strings.Contains(detail, "no process owns") {
			t.Errorf("broker is %s (%s), want stopped without an owner", state, detail)
		}
	})

	t.Run("no owner with a damaged PID file", func(t *testing.T) {
		socket := testBusAt(t, filepath.Join(t.TempDir(), "bus"))
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "broker-proxy.pid"), []byte("not-a-pid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
		state, detail := Status(root)(doctor.ProxyBroker)
		if state != doctor.ProxyUnknown || !strings.Contains(detail, "no process owns") || !strings.Contains(detail, "does not hold exactly 1 positive number") {
			t.Errorf("broker is %s (%s), want unknown with both reasons", state, detail)
		}
	})
}
