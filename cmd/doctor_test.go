package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/frostyard/intuneme/internal/problemrec/problemrectest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var doctorHostIDs = []string{
	"host.nspawn", "host.image-tool", "host.display", "host.audio", "host.config",
	"host.rootfs", "host.helpers", "host.polkit", "host.container", "host.proxies", "host.udev",
}

func runDoctorCommand(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	oldStdout, oldStderr := clix.Stdout, clix.Stderr
	oldJSON, oldRoot, oldOutput := clix.JSONOutput, rootDir, doctorOutput
	oldErrors, oldUsage := rootCmd.SilenceErrors, rootCmd.SilenceUsage
	t.Cleanup(func() {
		clix.Stdout, clix.Stderr = oldStdout, oldStderr
		clix.JSONOutput, rootDir, doctorOutput = oldJSON, oldRoot, oldOutput
		rootCmd.SilenceErrors, rootCmd.SilenceUsage = oldErrors, oldUsage
	})
	var out, errOut bytes.Buffer
	clix.Stdout, clix.Stderr = &out, &errOut
	clix.JSONOutput, rootDir, doctorOutput = false, "", "text"
	rootCmd.SilenceErrors, rootCmd.SilenceUsage = true, true
	rootCmd.SetArgs(args)
	err = rootCmd.Execute()
	return out.String(), errOut.String(), err
}
func headlessEnv(t *testing.T, root string) (home, runtime string) {
	t.Helper()
	base := t.TempDir()
	home, runtime = filepath.Join(base, "home"), filepath.Join(base, "run")
	for _, dir := range []string{home, runtime, root} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	return home, runtime
}
func TestDoctorJSONShape(t *testing.T) {
	root := filepath.Join(t.TempDir(), "intuneme")
	headlessEnv(t, root)
	stdout, _, err := runDoctorCommand(t, "doctor", "--root", root, "--output", "json")
	if !errors.Is(err, doctor.ErrChecksFailed) {
		t.Fatalf("doctor err = %v, want ErrChecksFailed", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &top); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if len(top) != 2 || top["checks"] == nil || top["summary"] == nil {
		t.Fatalf("top-level keys = %v, want exactly checks and summary", top)
	}
	var checks []map[string]json.RawMessage
	if err := json.Unmarshal(top["checks"], &checks); err != nil {
		t.Fatalf("checks: %v", err)
	}
	if len(checks) != len(doctorHostIDs) {
		t.Fatalf("got %d checks, want %d", len(checks), len(doctorHostIDs))
	}
	counts := map[string]int{"pass": 0, "warn": 0, "fail": 0, "skip": 0}
	for i, check := range checks {
		var id, status, message string
		if err := json.Unmarshal(check["id"], &id); err != nil {
			t.Fatalf("check %d id: %v", i, err)
		}
		if id != doctorHostIDs[i] {
			t.Errorf("check %d id = %s, want %s", i, id, doctorHostIDs[i])
		}
		if err := json.Unmarshal(check["status"], &status); err != nil {
			t.Fatalf("check %d status: %v", i, err)
		}
		if _, ok := counts[status]; !ok {
			t.Errorf("check %s status = %q, not a known status", id, status)
		}
		counts[status]++
		if err := json.Unmarshal(check["message"], &message); err != nil || message == "" {
			t.Errorf("check %s message = %q, err %v", id, message, err)
		}
		allowed := map[string]bool{"id": true, "status": true, "message": true}
		if fix, ok := check["fix"]; ok {
			allowed["fix"] = true
			var text string
			if err := json.Unmarshal(fix, &text); err != nil || text == "" {
				t.Errorf("check %s fix = %q, err %v; an empty fix must be omitted", id, text, err)
			}
		}
		if len(check) != len(allowed) {
			t.Errorf("check %s keys = %v, want only %v", id, check, allowed)
		}
		for key := range check {
			if !allowed[key] {
				t.Errorf("check %s has unexpected key %q", id, key)
			}
		}
		if status == string(doctor.Pass) && check["fix"] != nil {
			t.Errorf("passing check %s has a fix", id)
		}
	}
	var summary map[string]int
	if err := json.Unmarshal(top["summary"], &summary); err != nil || len(summary) != 4 {
		t.Fatalf("summary = %v, err %v; want pass, warn, fail and skip", summary, err)
	}
	for _, key := range []string{"pass", "warn", "fail", "skip"} {
		if summary[key] != counts[key] {
			t.Errorf("summary.%s = %d, checks count %d", key, summary[key], counts[key])
		}
	}
}
func TestDoctorWritesNoFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "intuneme")
	home, runtime := headlessEnv(t, root)
	beforeHome, beforeRuntime, beforeRoot := snapshotTree(t, home), snapshotTree(t, runtime), snapshotTree(t, root)
	stdout, stderr, err := runDoctorCommand(t, "doctor", "--root", root)
	if !errors.Is(err, doctor.ErrChecksFailed) {
		t.Fatalf("doctor err = %v, want ErrChecksFailed (stdout %q, stderr %q)", err, stdout, stderr)
	}
	for _, want := range []string{"host.display", "fix:", "skip host.rootfs"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("text report does not contain %q:\n%s", want, stderr)
		}
	}
	if after := snapshotTree(t, home); !reflect.DeepEqual(beforeHome, after) {
		t.Errorf("doctor changed the home directory:\nbefore %v\nafter  %v", beforeHome, after)
	}
	if after := snapshotTree(t, runtime); !reflect.DeepEqual(beforeRuntime, after) {
		t.Errorf("doctor changed the runtime directory:\nbefore %v\nafter  %v", beforeRuntime, after)
	}
	if after := snapshotTree(t, root); !reflect.DeepEqual(beforeRoot, after) {
		t.Errorf("doctor changed the data directory:\nbefore %v\nafter  %v", beforeRoot, after)
	}
}
func TestDoctorRecordsNoProblem(t *testing.T) {
	s := problemrectest.Use(t, "0.21.0")
	root := filepath.Join(t.TempDir(), "intuneme")
	headlessEnv(t, root)
	if _, _, err := runDoctorCommand(t, "doctor", "--root", root); err == nil {
		t.Fatal("doctor should have reported the headless failure")
	}
	s.ExpectNone(100 * time.Millisecond)
}
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			files[rel] = fmt.Sprintf("dir %04o", info.Mode().Perm())
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		files[rel] = fmt.Sprintf("file %04o %d %s", info.Mode().Perm(), info.Size(), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return files
}
