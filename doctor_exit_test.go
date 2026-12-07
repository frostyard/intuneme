package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/frostyard/intuneme/internal/problemrec/problemrectest"
)

func runDoctorChild(t *testing.T, root, home, runtime, path, wayland string, jsonOutput bool, extra ...string) (int, string, string) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run=^$")
	c.Env = append(os.Environ(),
		envChild+"=doctor", envDoctorRoot+"="+root, "HOME="+home,
		"XDG_RUNTIME_DIR="+runtime, "PATH="+path, "DISPLAY=", "WAYLAND_DISPLAY="+wayland,
	)
	if jsonOutput {
		c.Env = append(c.Env, envDoctorJSON+"=1")
	}
	c.Env = append(c.Env, extra...)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run doctor child: %v", err)
		}
		code = exitErr.ExitCode()
	}
	return code, stdout.String(), stderr.String()
}
func doctorDirs(t *testing.T) (root, home, runtime string) {
	t.Helper()
	base := t.TempDir()
	root, home, runtime = filepath.Join(base, "intuneme"), filepath.Join(base, "home"), filepath.Join(base, "run")
	for _, dir := range []string{root, home, runtime} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root, home, runtime
}

// doctorBin writes the read tools the passing fixture needs and returns its
// directory.
func doctorBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"systemd-nspawn", "machinectl", "podman"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}
func waylandSocket(t *testing.T, runtime string) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(runtime, "wayland-0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
}
func TestDoctorExitStatus(t *testing.T) {
	t.Run("a fail exits 1", func(t *testing.T) {
		root, home, runtime := doctorDirs(t)
		code, _, stderr := runDoctorChild(t, root, home, runtime, os.Getenv("PATH"), "", false)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1; stderr:\n%s", code, stderr)
		}
		for _, want := range []string{"host.display", "fix:", "skip host.rootfs"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("text output does not contain %q:\n%s", want, stderr)
			}
		}
	})
	t.Run("warns and skips alone exit 0", func(t *testing.T) {
		root, home, runtime := doctorDirs(t)
		waylandSocket(t, runtime)
		code, _, stderr := runDoctorChild(t, root, home, runtime, doctorBin(t), "wayland-0", false)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
		}
	})
	t.Run("json output parses", func(t *testing.T) {
		root, home, runtime := doctorDirs(t)
		waylandSocket(t, runtime)
		code, stdout, stderr := runDoctorChild(t, root, home, runtime, doctorBin(t), "wayland-0", true)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr:\n%s", code, stderr)
		}
		var report map[string]any
		if err := json.Unmarshal([]byte(stdout), &report); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
		}
		if report["checks"] == nil || report["summary"] == nil {
			t.Errorf("JSON report lacks checks or summary: %s", stdout)
		}
	})
}

func TestDoctorStartupWritesNoProblem(t *testing.T) {
	for _, prefix := range []string{"", "--json", "--root"} {
		t.Run(prefix, func(t *testing.T) {
			s := problemrectest.NewSocket(t)
			root, home, runtime := doctorDirs(t)
			state := t.TempDir()
			if prefix == "--root" {
				prefix = "--root " + root
			}
			code, _, stderr := runDoctorChild(t, root, home, runtime, os.Getenv("PATH"), "", false,
				envVersion+"=0.21.0", envSocket+"="+s.Path, envDoctorPrefix+"="+prefix,
				"XDG_STATE_HOME="+state, "STATE_DIRECTORY=")
			if code != 1 {
				t.Fatalf("exit code = %d, want 1; stderr:\n%s", code, stderr)
			}
			s.ExpectNone(100 * time.Millisecond)
			entries, err := os.ReadDir(state)
			if err != nil || len(entries) != 0 {
				t.Errorf("doctor wrote state: entries %v, err %v", entries, err)
			}
		})
	}
}
