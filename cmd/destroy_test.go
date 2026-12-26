package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/frostyard/intuneme/internal/udev"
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
	home, root, rec := setupDestroy(t, false)
	clix.DryRun = true
	entry := filepath.Join(home, "Intune/.config/intune")
	writeDestroyFixture(t, entry, "reg.toml")

	if err := destroyCmd.RunE(destroyCmd, nil); err != nil {
		t.Fatalf("destroy --dry-run failed: %v", err)
	}

	joined := strings.Join(rec.messages, "\n")

	for _, want := range []string{
		"Would remove udev rules",
		"Would remove polkit rule",
		"Would remove rootfs at",
		fmt.Sprintf("Would attempt to remove enrollment entry %q", entry),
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
		"Would remove ~/Intune",
		"Intune/.cache/intune-portal", // Absent enrollment entries are silent.
	} {
		if strings.Contains(joined, notWant) {
			t.Errorf("dry-run output should not contain %q without --all\ngot:\n%s", notWant, joined)
		}
	}
	if len(rec.warnings) > 0 {
		t.Errorf("unexpected warnings: %v", rec.warnings)
	}
	assertState(t, entry, "reg.toml", "reg.toml")
	if _, err := os.Stat(filepath.Join(root, "rootfs")); err != nil {
		t.Fatalf("dry-run changed the rootfs: %v", err)
	}
}

func TestDestroyDryRunAll(t *testing.T) {
	_, _, rec := setupDestroy(t, true)
	clix.DryRun = true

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
		"Would remove ~/Intune (only the link if it is a symlink)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("--all dry-run output missing %q\ngot:\n%s", want, joined)
		}
	}

	if strings.Contains(joined, "Would attempt to remove enrollment entry") {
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
	failRemove       string
}

func (r *destroyRecreateRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "machinectl" {
		return nil, errors.New("machine not registered")
	}
	if name == "sudo" && len(args) > 2 && args[0] == "rm" && slices.Contains(args[2:], r.failRemove) {
		return nil, errors.New("simulated removal failure")
	}
	if name == "sudo" && len(args) == 3 && args[0] == "rm" && args[1] == "-rf" &&
		(args[2] == r.active || args[2] == r.previous) {
		return exec.Command("rm", args[1:]...).CombinedOutput()
	}
	return nil, nil
}

func (r *destroyRecreateRunner) RunAttached(string, ...string) error { return nil }

func setupDestroy(t *testing.T, all bool) (home, root string, rec *initTestReporter) {
	t.Helper()
	home, root = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	active := filepath.Join(root, "rootfs")
	recreateMust(t, os.Mkdir(active, 0o755))
	writeRootfsConfig(t, root, active)
	useRootDir(t, root)
	rec = useInitTestReporter(t)

	origRunner, origDry, origVerbose, origAll := newDestroyRunner, clix.DryRun, clix.Verbose, destroyAll
	newDestroyRunner = func() runner.Runner { return &destroyRecreateRunner{active: active} }
	clix.DryRun, clix.Verbose, destroyAll = false, false, all
	t.Cleanup(func() {
		newDestroyRunner, clix.DryRun, clix.Verbose, destroyAll = origRunner, origDry, origVerbose, origAll
	})
	return home, root, rec
}

func writeDestroyFixture(t *testing.T, base, name string) {
	t.Helper()
	path := filepath.Join(base, name)
	recreateMust(t, os.MkdirAll(filepath.Dir(path), 0o755))
	recreateMust(t, os.WriteFile(path, []byte(name), 0o644))
}

func TestDestroyFileScope(t *testing.T) {
	for _, tc := range []struct {
		name string
		all  bool
	}{{"plain", false}, {"all", true}} {
		t.Run(tc.name, func(t *testing.T) {
			home, root, rec := setupDestroy(t, tc.all)
			// These are the enrollment directories listed in the storage reference.
			state := []string{
				"Intune/.config/intune",
				"Intune/.local/share/intune",
				"Intune/.local/share/intune-portal",
				"Intune/.local/share/keyrings",
				"Intune/.local/state/microsoft-identity-broker",
				"Intune/.cache/intune-portal",
			}
			for _, dir := range state {
				writeDestroyFixture(t, home, dir+"/state")
			}
			allOnly := []string{
				"Intune/notes.txt",
				"Intune/Downloads/report.pdf",
				"Intune/.config/microsoft-edge/Default/Preferences",
				"Intune/.local/share/intune-notes/notes.txt",
				".local/share/gnome-shell/extensions/intuneme@frostyard.org/metadata.json",
				".local/share/dbus-1/services/com.microsoft.identity.broker1.service",
			}
			alwaysKeep := []string{
				"Downloads/report.pdf",
				".local/share/gnome-shell/extensions/other@example.org/metadata.json",
				".local/share/dbus-1/services/org.example.Other.service",
			}
			for _, name := range append(allOnly, alwaysKeep...) {
				writeDestroyFixture(t, home, name)
			}
			writeDestroyFixture(t, root, "keep-until-all")
			recreateMust(t, os.Symlink("../Downloads", filepath.Join(home, "Intune", "host-downloads")))

			recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

			if len(rec.warnings) > 0 || !strings.Contains(strings.Join(rec.messages, "\n"), "Destroyed.") {
				t.Errorf("successful destroy: messages %v, warnings %v", rec.messages, rec.warnings)
			}
			assertAbsent(t, filepath.Join(root, "rootfs"))
			assertAbsent(t, filepath.Join(root, "config.toml"))
			for _, name := range alwaysKeep {
				assertState(t, home, name, name)
			}
			if tc.all {
				assertAbsent(t, root)
				assertAbsent(t, filepath.Join(home, "Intune"))
				assertAbsent(t, filepath.Join(home, ".local/share/gnome-shell/extensions/intuneme@frostyard.org"))
				assertAbsent(t, filepath.Join(home, ".local/share/dbus-1/services/com.microsoft.identity.broker1.service"))
			} else {
				assertState(t, root, "keep-until-all", "keep-until-all")
				for _, name := range allOnly {
					assertState(t, home, name, name)
				}
				for _, dir := range state {
					assertAbsent(t, filepath.Join(home, dir))
				}
			}
		})
	}
}

func TestDestroyPreservesFilesBehindSymlinkedStateParents(t *testing.T) {
	for _, tc := range []struct {
		name, link, target string
		files, skipped     []string
	}{
		{
			name: "intune-home", link: "Intune", target: "Downloads",
			files: []string{"Downloads/.config/intune/reg.toml", "Downloads/.local/share/keyrings/login.keyring"},
			skipped: []string{".config/intune", ".local/share/intune", ".local/share/intune-portal",
				".local/share/keyrings", ".local/state/microsoft-identity-broker", ".cache/intune-portal"},
		},
		{
			name: "state-parent", link: "Intune/.local/share", target: "../Downloads",
			files:   []string{"Intune/Downloads/intune/notes.txt"},
			skipped: []string{".local/share/intune", ".local/share/intune-portal", ".local/share/keyrings"},
		},
	} {
		for _, mode := range []string{"plain", "dry-run"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				home, _, rec := setupDestroy(t, false)
				dryRun := mode == "dry-run"
				clix.DryRun = dryRun
				for _, file := range tc.files {
					writeDestroyFixture(t, home, file)
				}
				link := filepath.Join(home, tc.link)
				recreateMust(t, os.MkdirAll(filepath.Dir(link), 0o755))
				recreateMust(t, os.Symlink(tc.target, link))

				recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

				for _, file := range tc.files {
					assertState(t, home, file, file)
				}
				messages := strings.Join(rec.messages, "\n")
				warnings := strings.Join(rec.warnings, "\n")
				if len(rec.warnings) != len(tc.skipped) {
					t.Errorf("wanted %d warnings, got %q", len(tc.skipped), warnings)
				}
				for _, entry := range tc.skipped {
					path := filepath.Join(home, "Intune", entry)
					want := fmt.Sprintf("Skipped enrollment cleanup for %q", path)
					if dryRun {
						want = fmt.Sprintf("[dry-run] Would skip enrollment cleanup for %q", path)
					}
					if !strings.Contains(warnings, want) || strings.Contains(messages, path) {
						t.Errorf("want %q only as a warning; messages %q, warnings %q", want, messages, warnings)
					}
				}
				if strings.Contains(messages, "Would clean Intune state") || strings.Contains(messages, "Destroyed.") ||
					strings.Contains(messages, "enrollment cleanup incomplete") == dryRun {
					t.Errorf("misleading destroy output: %q", messages)
				}
			})
		}
	}
}

func TestDestroyReportsFailedEnrollmentRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove files in read-only directories")
	}
	home, _, rec := setupDestroy(t, false)
	blocked := filepath.Join(home, "Intune/.config/intune")
	writeDestroyFixture(t, blocked, "reg.toml")
	recreateMust(t, os.Chmod(blocked, 0o555))
	t.Cleanup(func() { recreateMust(t, os.Chmod(blocked, 0o755)) })
	writeDestroyFixture(t, home, "Intune/.cache/intune-portal/state")

	recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

	assertState(t, blocked, "reg.toml", "reg.toml")
	assertAbsent(t, filepath.Join(home, "Intune/.cache/intune-portal"))
	want := fmt.Sprintf("Failed enrollment cleanup for %q:", blocked)
	if len(rec.warnings) != 1 || !strings.HasPrefix(rec.warnings[0], want) {
		t.Errorf("expected one warning starting with %q, got %q", want, rec.warnings)
	}
	messages := strings.Join(rec.messages, "\n")
	if !strings.Contains(messages, "enrollment cleanup incomplete") || strings.Contains(messages, "Destroyed.") {
		t.Errorf("misleading destroy output: %q", messages)
	}
}

func TestDestroyUnlinksEnrollmentSymlinks(t *testing.T) {
	home, _, rec := setupDestroy(t, false)
	writeDestroyFixture(t, home, "Downloads/notes.txt")
	for _, link := range []string{"Intune/.config/intune", "Intune/.local/share/keyrings/nested"} {
		path := filepath.Join(home, link)
		recreateMust(t, os.MkdirAll(filepath.Dir(path), 0o755))
		recreateMust(t, os.Symlink(filepath.Join(home, "Downloads"), path))
	}

	recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

	assertAbsent(t, filepath.Join(home, "Intune/.config/intune"))
	assertAbsent(t, filepath.Join(home, "Intune/.local/share/keyrings"))
	assertState(t, home, "Downloads/notes.txt", "Downloads/notes.txt")
	if len(rec.warnings) > 0 {
		t.Errorf("unexpected warnings: %v", rec.warnings)
	}
}

func TestDestroyAllUnlinksIntuneHome(t *testing.T) {
	for _, mode := range []string{"destroy", "dry-run"} {
		t.Run(mode, func(t *testing.T) {
			home, root, rec := setupDestroy(t, true)
			clix.DryRun = mode == "dry-run"
			link := filepath.Join(home, "Intune")
			target := filepath.Join(home, "disk/Intune")
			writeDestroyFixture(t, filepath.Join(target, ".config/intune"), "reg.toml")
			recreateMust(t, os.Symlink("disk/Intune", link))

			recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

			assertState(t, filepath.Join(target, ".config/intune"), "reg.toml", "reg.toml")
			warnings := strings.Join(rec.warnings, "\n")
			if !strings.Contains(warnings, fmt.Sprintf("target %q", target)) {
				t.Errorf("warning did not name preserved target %q: %q", target, warnings)
			}
			if clix.DryRun {
				if got, err := os.Readlink(link); err != nil || got != "disk/Intune" {
					t.Errorf("dry-run changed symlink: readlink = %q, %v", got, err)
				}
				if _, err := os.Stat(filepath.Join(root, "rootfs")); err != nil {
					t.Fatalf("dry-run changed the rootfs: %v", err)
				}
				return
			}
			assertAbsent(t, link)
			assertAbsent(t, root)
			assertDestroyAllIncomplete(t, rec)
		})
	}
}

func TestDestroyAllReportsFailedRemoval(t *testing.T) {
	home, root, rec := setupDestroy(t, true)
	// A non-empty directory cannot be removed as a file, even by root.
	blocked := filepath.Join(home, ".local/share/dbus-1/services/com.microsoft.identity.broker1.service")
	writeDestroyFixture(t, blocked, "keep")
	writeDestroyFixture(t, home, "Intune/.config/intune/reg.toml")

	recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

	assertState(t, blocked, "keep", "keep")
	assertAbsent(t, filepath.Join(home, "Intune"))
	assertAbsent(t, root)
	warnings := strings.Join(rec.warnings, "\n")
	if !strings.Contains(warnings, blocked) {
		t.Errorf("warning did not name failed removal %q: %q", blocked, warnings)
	}
	assertDestroyAllIncomplete(t, rec)
}

func TestDestroyAllReportsFailedHostRemovals(t *testing.T) {
	for _, tc := range []struct {
		artifact, path string
	}{
		{"udev artifacts", udev.StateDir},
		{"polkit rule", "/etc/polkit-1/rules.d/50-intuneme.rules"},
		{"sudoers rule and helpers", "/etc/sudoers.d/intuneme-exec"},
		{"polkit policy action", "/etc/polkit-1/actions/org.frostyard.intuneme.policy"},
	} {
		t.Run(tc.artifact, func(t *testing.T) {
			_, root, rec := setupDestroy(t, true)
			newDestroyRunner = func() runner.Runner {
				return &destroyRecreateRunner{active: filepath.Join(root, "rootfs"), failRemove: tc.path}
			}

			recreateMust(t, destroyCmd.RunE(destroyCmd, nil))

			assertAbsent(t, root)
			if warnings := strings.Join(rec.warnings, "\n"); !strings.Contains(warnings, "Failed to remove "+tc.artifact) {
				t.Errorf("warning did not name %s: %q", tc.artifact, warnings)
			}
			assertDestroyAllIncomplete(t, rec)
		})
	}
}

func assertDestroyAllIncomplete(t *testing.T, rec *initTestReporter) {
	t.Helper()
	messages := strings.Join(rec.messages, "\n")
	if !strings.Contains(messages, "cleanup incomplete") || strings.Contains(messages, "Destroyed.") {
		t.Errorf("misleading destroy --all output: %q", messages)
	}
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
