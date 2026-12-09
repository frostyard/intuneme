package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildReleaseBinary builds the CLI with a release version, so the problem
// recorder is live and its crash file shows whether startup side effects ran.
func buildReleaseBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "intuneme")
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version=0.21.0", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// runReleaseBinary runs bin in a temporary home, runtime and state directory.
// A ROOT argument is replaced by the case's data root.
func runReleaseBinary(t *testing.T, bin, state, root string, args []string) string {
	t.Helper()
	home, runtime := t.TempDir(), t.TempDir()
	var argv []string
	for _, arg := range args {
		if arg == "ROOT" {
			arg = root
		}
		argv = append(argv, arg)
	}
	cmd := exec.Command(bin, argv...)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"XDG_RUNTIME_DIR="+runtime,
		"XDG_STATE_HOME="+state,
		"STATE_DIRECTORY=",
		"DISPLAY=",
		"WAYLAND_DISPLAY=",
		"DBUS_SESSION_BUS_ADDRESS=",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatalf("%v: %v", argv, err)
		}
	}
	return string(out)
}

// crashFiles lists the crash files a release build left in state.
func crashFiles(state string) []string {
	files, _ := filepath.Glob(filepath.Join(state, "frostyard-problems", "org.frostyard.intuneme", "*.crash*"))
	return files
}

func TestDoctorStartupWritesNoCrashFile(t *testing.T) {
	bin := buildReleaseBinary(t)
	cases := [][]string{
		{"doctor"},
		{"doctor", "--output", "json"},
		{"--output", "json", "doctor"},
		{"--root", "ROOT", "doctor"},
		{"--json", "doctor"},
		{"--verbose", "--output", "json", "doctor"},
		{"--output", "json", "--root", "ROOT", "doctor"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			state, root := t.TempDir(), filepath.Join(t.TempDir(), "root")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			runReleaseBinary(t, bin, state, root, args)
			if files := crashFiles(state); len(files) != 0 {
				t.Errorf("doctor wrote crash files: %v", files)
			}
		})
	}

	// The negative control: the same build writing a crash file when it should,
	// so the assertion above can see a write. An unknown command still starts
	// the recorder.
	t.Run("version", func(t *testing.T) {
		state := t.TempDir()
		runReleaseBinary(t, bin, state, filepath.Join(t.TempDir(), "root"), []string{"version"})
		if files := crashFiles(state); len(files) == 0 {
			t.Error("a release build wrote no crash file for version; the check cannot see a write")
		}
	})
}
