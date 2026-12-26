package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/nshelper"
	"github.com/frostyard/intuneme/internal/udev"
)

func TestMain(m *testing.M) {
	rep = clix.NewReporter()
	os.Exit(m.Run())
}

type stopMockRunner struct {
	commands      []string
	showCallCount int
	showFailAfter int // machinectl show returns error after this many calls
	poweroffErr   error
}

func (m *stopMockRunner) Run(name string, args ...string) ([]byte, error) {
	m.commands = append(m.commands, strings.Join(append([]string{name}, args...), " "))
	if name == "sudo" && len(args) >= 2 && ((args[0] == nshelper.MachineHelperPath && args[1] == "stop") || (args[0] == "machinectl" && args[1] == "poweroff")) {
		return nil, m.poweroffErr
	}
	if name == "machinectl" && len(args) > 0 && args[0] == "show" {
		m.showCallCount++
		if m.showCallCount > m.showFailAfter {
			return nil, fmt.Errorf("machine not found")
		}
		return []byte("Name=intuneme\n"), nil
	}
	return nil, nil
}

func (m *stopMockRunner) RunAttached(string, ...string) error   { return nil }
func (m *stopMockRunner) RunBackground(string, ...string) error { return nil }
func (m *stopMockRunner) LookPath(name string) (string, error) {
	return "/usr/bin/" + name, nil
}

func TestRunStop_WaitsForShutdown(t *testing.T) {
	// Container is "running" for first 3 show calls, then stops
	r := &stopMockRunner{showFailAfter: 3}

	err := runStop(r, t.TempDir(), 1*time.Millisecond, 100)
	if err != nil {
		t.Fatalf("runStop returned error: %v", err)
	}
	// showCallCount: 1 for initial IsRunning check + polls until deregistered
	if r.showCallCount < 2 {
		t.Errorf("expected multiple show calls (poll loop), got %d", r.showCallCount)
	}
}

func TestRunStop_NotRunning(t *testing.T) {
	// Container is not running (show fails immediately)
	r := &stopMockRunner{showFailAfter: 0}

	err := runStop(r, t.TempDir(), 1*time.Millisecond, 100)
	if err != nil {
		t.Fatalf("runStop returned error: %v", err)
	}
}

func TestRunStop_PoweroffError(t *testing.T) {
	r := &stopMockRunner{
		showFailAfter: 100, // always running
		poweroffErr:   fmt.Errorf("permission denied"),
	}

	err := runStop(r, t.TempDir(), 1*time.Millisecond, 100)
	if err == nil {
		t.Fatal("expected error from poweroff failure")
	}
	if !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("expected stop error, got: %v", err)
	}
}

func TestRunStop_Timeout(t *testing.T) {
	// Container never stops — show always succeeds
	r := &stopMockRunner{showFailAfter: 1000}

	err := runStop(r, t.TempDir(), 1*time.Millisecond, 5)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "did not stop") {
		t.Errorf("expected timeout message, got: %v", err)
	}
	// Effective timeout = 1ms * 5 = 5ms; verify it appears in the error
	if !strings.Contains(err.Error(), "5ms") {
		t.Errorf("expected computed timeout in error message, got: %v", err)
	}
}

func TestRunStopCleansUpHotplug(t *testing.T) {
	r := &stopMockRunner{showFailAfter: 1}
	if err := runStop(r, t.TempDir(), 0, 1); err != nil {
		t.Fatal(err)
	}
	// State cleanup is requested even when no rule files are present. The
	// udev package tests rule deletion and reload with a simulated install.
	if !slices.Contains(r.commands, "sudo rm -rf "+udev.StateDir) {
		t.Errorf("stop did not clean up hotplug artifacts; got %q", r.commands)
	}
}

func TestRunStopStopsEnabledProxies(t *testing.T) {
	root := t.TempDir()
	config := "broker_proxy = true\nnotify_proxy = true\nscreencast_proxy = true\n"
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	type proxy struct {
		path string
		cmd  *exec.Cmd
		done chan struct{}
	}
	var proxies []proxy
	for _, name := range []string{"broker-proxy", "notify-proxy", "screencast-proxy"} {
		// Stand in for a running proxy with a child owned by this test. No
		// session bus, real proxy, or live PID file is used.
		p := proxy{
			path: filepath.Join(root, name+".pid"),
			cmd:  exec.CommandContext(t.Context(), "sleep", "60"),
			done: make(chan struct{}),
		}
		if err := p.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			_ = p.cmd.Wait()
			close(p.done)
		}()
		t.Cleanup(func() {
			_ = p.cmd.Process.Kill()
			<-p.done
		})
		if err := os.WriteFile(p.path, fmt.Appendf(nil, "%d\n", p.cmd.Process.Pid), 0o600); err != nil {
			t.Fatal(err)
		}
		proxies = append(proxies, p)
	}

	if err := runStop(&stopMockRunner{showFailAfter: 1}, root, 0, 1); err != nil {
		t.Fatal(err)
	}
	for _, p := range proxies {
		select {
		case <-p.done:
			status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || status.Signal() != syscall.SIGINT {
				t.Errorf("%s: child did not exit by SIGINT: %v", filepath.Base(p.path), p.cmd.ProcessState)
			}
		case <-time.After(time.Second):
			t.Errorf("%s: child is still running", filepath.Base(p.path))
		}
		if _, err := os.Stat(p.path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("proxy PID file not removed: %s: %v", p.path, err)
		}
	}
}
