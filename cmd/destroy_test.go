package cmd

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/runner"
)

// messageRecorder captures Message calls for test assertions.
type messageRecorder struct {
	messages []string
}

func (r *messageRecorder) Step(int, int, string)       {}
func (r *messageRecorder) Progress(int, string)        {}
func (r *messageRecorder) MessagePlain(string, ...any) {}
func (r *messageRecorder) Warning(string, ...any)      {}
func (r *messageRecorder) Error(error, string)         {}
func (r *messageRecorder) Complete(string, any)        {}
func (r *messageRecorder) IsJSON() bool                { return false }
func (r *messageRecorder) Message(format string, args ...any) {
	if len(args) > 0 {
		r.messages = append(r.messages, fmt.Sprintf(format, args...))
	} else {
		r.messages = append(r.messages, format)
	}
}

func TestDestroyDryRun(t *testing.T) {
	rec := &messageRecorder{}
	origRep := rep
	rep = rec
	defer func() { rep = origRep }()

	origDryRun := clix.DryRun
	clix.DryRun = true
	defer func() { clix.DryRun = origDryRun }()

	origAll := destroyAll
	destroyAll = false
	defer func() { destroyAll = origAll }()

	origRoot := rootDir
	rootDir = t.TempDir()
	defer func() { rootDir = origRoot }()

	if err := destroyCmd.RunE(destroyCmd, nil); err != nil {
		t.Fatalf("destroy --dry-run failed: %v", err)
	}

	joined := strings.Join(rec.messages, "\n")

	for _, want := range []string{
		"Would remove udev rules",
		"Would remove polkit rule",
		"Would remove rootfs at",
		"Would clean Intune state from ~/Intune",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("dry-run output missing %q\ngot:\n%s", want, joined)
		}
	}

	// Default dry-run must NOT include --all messages.
	for _, notWant := range []string{
		"Would disable and remove GNOME extension",
		"Would remove polkit policy action",
		"Would remove D-Bus broker service file",
		"Would remove ~/Intune entirely",
	} {
		if strings.Contains(joined, notWant) {
			t.Errorf("dry-run output should not contain %q without --all\ngot:\n%s", notWant, joined)
		}
	}
}

func TestDestroyDryRunAll(t *testing.T) {
	rec := &messageRecorder{}
	origRep := rep
	rep = rec
	defer func() { rep = origRep }()

	origDryRun := clix.DryRun
	clix.DryRun = true
	defer func() { clix.DryRun = origDryRun }()

	origAll := destroyAll
	destroyAll = true
	defer func() { destroyAll = origAll }()

	origRoot := rootDir
	rootDir = t.TempDir()
	defer func() { rootDir = origRoot }()

	if err := destroyCmd.RunE(destroyCmd, nil); err != nil {
		t.Fatalf("destroy --all --dry-run failed: %v", err)
	}

	joined := strings.Join(rec.messages, "\n")

	for _, want := range []string{
		"Would remove udev rules",
		"Would remove polkit rule",
		"Would remove rootfs at",
		"Would disable and remove GNOME extension",
		"Would remove polkit policy action",
		"Would remove D-Bus broker service file",
		"Would remove ~/Intune entirely",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("--all dry-run output missing %q\ngot:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, "Would clean Intune state from ~/Intune") {
		t.Errorf("--all dry-run should not contain default cleanup message\ngot:\n%s", joined)
	}
}

func TestDestroyHelpShowsAllFlag(t *testing.T) {
	usage := destroyCmd.UsageString()
	if !strings.Contains(usage, "--all") {
		t.Errorf("destroy --help should show --all flag\ngot:\n%s", usage)
	}
}

// Only run real rm on the two fixture paths, never on host files.
type destroyRecreateRunner struct {
	runner.Runner
	active, previous string
}

func (r *destroyRecreateRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "machinectl" {
		return nil, errors.New("machine not registered")
	}
	if name == "sudo" && len(args) == 3 && args[0] == "rm" && args[1] == "-rf" &&
		(args[2] == r.active || args[2] == r.previous) {
		return exec.Command("rm", args[1:]...).CombinedOutput()
	}
	return nil, nil
}

func TestDestroyRemovesRetainedRootfs(t *testing.T) {
	root, active, r, state := setupRecreateFS(t)
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
	assertState(t, r.stage, brokerKey, state[brokerKey])
	assertState(t, r.stage, brokerCert, state[brokerCert])

	origRunner, origAll := newDestroyRunner, destroyAll
	newDestroyRunner = func() runner.Runner { return &destroyRecreateRunner{active: active, previous: r.stage} }
	destroyAll = false // Default destroy must erase the previous generation too.
	t.Cleanup(func() { newDestroyRunner, destroyAll = origRunner, origAll })
	recreateMust(t, destroyCmd.RunE(destroyCmd, nil))
	assertAbsent(t, r.stage)
	assertAbsent(t, active)
	assertAbsent(t, filepath.Join(root, recreateRecord))
}
