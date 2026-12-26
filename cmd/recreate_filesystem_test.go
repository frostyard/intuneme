package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/config"
	"github.com/frostyard/intuneme/internal/nshelper"
	"github.com/frostyard/intuneme/internal/runner"
	"golang.org/x/sys/unix"
)

const (
	brokerKey  = "etc/microsoft/identity-broker/private/drs_device-key.pem"
	brokerCert = "etc/microsoft/identity-broker/certs/drs_device-cert.pem"
	legacyDB   = "var/lib/microsoft-identity-device-broker/device.db"
	intuneDB   = "var/lib/intune/local-state.db"
)

var errRecreateInjected = errors.New("injected recreate failure")

// Only the registry/container runtime, sudo and privileged ownership change
// are simulated. Read, copy, install, delete and the exchange use the real
// filesystem. The fixture matches the system paths and initial directory
// modes in the v0.26.0 image, without requiring a tenant or user namespaces.
type recreateFSRunner struct {
	t              *testing.T
	base, username string
	fail, stage    string
	running        bool
	legacyInImage  bool
	calls          []string
}

func (r *recreateFSRunner) image(path string) error {
	dirs := map[string]os.FileMode{
		"etc/microsoft/identity-broker/private": 0o700,
		"etc/microsoft/identity-broker/certs":   0o700,
		"etc/systemd/system":                    0o755,
		"var/lib/dbus":                          0o755,
	}
	if r.legacyInImage {
		dirs[filepath.Dir(legacyDB)] = 0o700
	}
	for dir, mode := range dirs {
		if err := os.MkdirAll(filepath.Join(path, dir), 0o755); err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(path, dir), mode); err != nil {
			return err
		}
	}
	uid, gid := os.Getuid(), os.Getgid()
	for name, content := range map[string]string{
		"etc/passwd":              fmt.Sprintf("%s:x:%d:%d::/home/%s:/bin/bash\n", r.username, uid, gid, r.username),
		"etc/group":               "root:x:0:\n",
		"etc/hostname":            "image-name\n",
		"etc/shadow":              r.username + ":!:20000:0:99999:7:::\n",
		"etc/machine-id":          "00000000000000000000000000000001\n",
		"var/lib/dbus/machine-id": "00000000000000000000000000000001\n",
	} {
		if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (r *recreateFSRunner) Run(name string, args ...string) ([]byte, error) {
	r.t.Helper()
	command := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, command)
	if r.fail != "" && r.fail != "ownership" && strings.Contains(strings.ReplaceAll(command, r.base, "$BASE"), r.fail) {
		return []byte("no space left on device"), errRecreateInjected
	}
	switch name {
	case "podman":
		return nil, nil
	case "machinectl":
		if r.running {
			return []byte("intuneme container systemd-nspawn\n"), nil
		}
		if args[0] == "show" {
			return nil, errors.New("machine not registered")
		}
		return nil, nil
	case "sudo":
		switch args[0] {
		case "-v", "chown", "sync":
			return nil, nil
		case "systemd-nspawn":
			// Account provisioner: the fixture already has the correct user.
			return nil, nil
		case "machinectl", nshelper.MachineHelperPath:
			r.running = false
			return nil, nil
		case "tar":
			r.stage = args[len(args)-1]
			r.checkPath(r.stage)
			st, err := os.Stat(r.stage)
			recreateMust(r.t, err)
			if st.Mode().Perm() != 0o755 {
				r.t.Fatal("staging directory mode was not set before extraction")
			}
			return nil, r.image(r.stage)
		case "cat", "cp", "rm", "mkdir", "chmod", "install", "ln":
			for _, arg := range args[1:] {
				if filepath.IsAbs(arg) {
					r.checkPath(arg)
				}
			}
			return exec.Command(args[0], args[1:]...).CombinedOutput()
		}
	}
	r.t.Fatalf("unexpected command: %s", command)
	return nil, nil
}

func (r *recreateFSRunner) checkPath(path string) {
	r.t.Helper()
	if !strings.HasPrefix(filepath.Clean(path), r.base+"/") {
		r.t.Fatalf("fixture runner refused operation outside temp directory: %s", path)
	}
}

func (r *recreateFSRunner) RunAttached(name string, args ...string) error {
	_, err := r.Run(name, args...)
	return err
}

func (r *recreateFSRunner) RunBackground(name string, args ...string) error {
	_, err := r.Run(name, args...)
	return err
}

func (r *recreateFSRunner) LookPath(name string) (string, error) {
	if name == "podman" {
		return "/usr/bin/podman", nil
	}
	return "", os.ErrNotExist
}

func recreateMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertState(t *testing.T, rootfs, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(rootfs, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
	}
}

func setupRecreateFS(t *testing.T) (string, string, *recreateFSRunner, map[string]string) {
	t.Helper()
	base := t.TempDir()
	for _, dir := range []string{"home", "tmp", "data/rootfs"} {
		recreateMust(t, os.MkdirAll(filepath.Join(base, dir), 0o755))
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("TMPDIR", filepath.Join(base, "tmp"))
	root := filepath.Join(base, "data")
	active := filepath.Join(root, "rootfs")
	u, err := user.Current()
	recreateMust(t, err)
	r := &recreateFSRunner{t: t, base: base, username: u.Username, running: true}
	recreateMust(t, r.image(active))
	writeRootfsConfig(t, root, active)
	state := map[string]string{
		brokerKey: "device private key", brokerCert: "device certificate",
		legacyDB: "older broker state", intuneDB: "intune daemon state",
		"etc/machine-id":          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
		"var/lib/dbus/machine-id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
		"etc/shadow":              r.username + ":$y$existing-hash:20501:0:99999:7:::\n",
	}
	for name, content := range state {
		path := filepath.Join(active, name)
		recreateMust(t, os.MkdirAll(filepath.Dir(path), 0o700))
		recreateMust(t, os.WriteFile(path, []byte(content), 0o600))
	}
	useRootDir(t, root)
	useInitTestReporter(t)
	useSignatureCheck(t, func(context.Context, string) (string, error) { return "verified@sha256:abcdef", nil })
	oldRunner, oldVerify := newRecreateRunner, verifyRecreateRootfs
	newRecreateRunner = func() runner.Runner { return r }
	verifyRecreateRootfs = func(path string) error {
		if r.fail == "ownership" {
			return errRecreateInjected
		}
		if os.Getuid() == 0 {
			return oldVerify(path)
		}
		return nil
	}
	oldDry, oldSkip := clix.DryRun, skipSignatureRecreate
	clix.DryRun, skipSignatureRecreate = false, false
	t.Cleanup(func() {
		newRecreateRunner, verifyRecreateRootfs = oldRunner, oldVerify
		clix.DryRun, skipSignatureRecreate = oldDry, oldSkip
	})
	return root, active, r, state
}

func TestRecreatePreservesSystemEnrollment(t *testing.T) {
	for _, existingLegacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("image already ships legacy directory=%v", existingLegacy), func(t *testing.T) {
			root, active, r, state := setupRecreateFS(t)
			r.legacyInImage = existingLegacy
			key := filepath.Join(active, brokerKey)
			recreateMust(t, unix.Setxattr(key, "user.enrollment", []byte("preserve"), 0))
			old, err := os.Stat(active)
			recreateMust(t, err)
			recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
			for name, content := range state {
				assertState(t, active, name, content)
				assertState(t, r.stage, name, content)
			}
			// The old tree is retained by inode, not a copy; the new tree is
			// the one pulled by digest and provisioned with the host name.
			previous, err := os.Stat(r.stage)
			recreateMust(t, err)
			if !os.SameFile(previous, old) || containerHostnameFromRootfs(active) == "image-name" {
				t.Fatal("replacement was not provisioned and exchanged with the original")
			}
			const unitLink = "etc/systemd/system/multi-user.target.wants/fix-home-ownership.service"
			target, err := os.Readlink(filepath.Join(active, unitLink))
			if err != nil || target != "../fix-home-ownership.service" {
				t.Fatalf("unit link depends on staging path: %s, %v", target, err)
			}
			if !strings.Contains(strings.Join(r.calls, "\n"), "podman pull verified@sha256:abcdef") {
				t.Fatal("pull did not use the verified digest")
			}
			for _, path := range []string{brokerKey, filepath.Dir(brokerKey), legacyDB} {
				a, err := os.Stat(filepath.Join(active, path))
				recreateMust(t, err)
				b, err := os.Stat(filepath.Join(r.stage, path))
				recreateMust(t, err)
				x, y := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
				if a.Mode() != b.Mode() || x.Uid != y.Uid || x.Gid != y.Gid {
					t.Fatalf("metadata changed for %s: %v %d:%d -> %v %d:%d", path, b.Mode(), y.Uid, y.Gid, a.Mode(), x.Uid, x.Gid)
				}
			}
			val := make([]byte, 64)
			n, err := unix.Getxattr(key, "user.enrollment", val)
			recreateMust(t, err)
			if string(val[:n]) != "preserve" {
				t.Fatalf("xattr = %q", val[:n])
			}
			if err := recreateCmd.RunE(recreateCmd, nil); err == nil ||
				!strings.Contains(err.Error(), "run 'intuneme stop' if the container is running, then run 'intuneme start'") {
				t.Fatalf("recreate did not explain how to finish the first boot: %v", err)
			}
			assertState(t, r.stage, brokerKey, state[brokerKey])
			testRecreateFirstBoot(t, root, r.stage)
		})
	}
}

// Use the normal start command path; only commands not relevant to the real
// rm (boot/host security migration) are simulated.
func testRecreateFirstBoot(t *testing.T, root, previous string) {
	t.Helper()
	mockLaunchInstall(t)
	shortLingerRetries(t)
	r := &recreateBootRunner{previous: previous}
	r.failLinger = true
	if err := runStart(r, root); err == nil {
		t.Fatal("failed start succeeded")
	}
	if _, err := os.Stat(previous); err != nil {
		t.Fatalf("failed first start discarded previous rootfs: %v", err)
	}
	r.booted, r.failLinger = false, false
	recreateMust(t, runStart(r, root))
	if _, err := os.Stat(previous); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful cold boot did not discard previous rootfs: %v", err)
	}
}

type recreateBootRunner struct {
	coldBootRunner
	previous string
}

func (r *recreateBootRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "sudo" && len(args) == 3 && args[0] == "rm" && args[1] == "-rf" && args[2] == r.previous {
		return exec.Command("rm", args[1:]...).CombinedOutput()
	}
	return r.coldBootRunner.Run(name, args...)
}

func TestRecreateFailureKeepsOldRootfsAndCanRetry(t *testing.T) {
	for _, fault := range []struct {
		fail       string
		beforeStop bool
	}{
		{"sudo -v", true}, {"podman pull", true}, {"sudo tar", true}, {"ownership", true},
		{"sudo systemd-nspawn", true}, {"/etc/hostname", true}, {"machinectl list", true}, {"poweroff", true},
		{"sudo cat", false}, {"/etc/shadow", false}, {"sudo cp -aT", false}, {"sudo sync", false}, {"exchange", false},
	} {
		t.Run(fault.fail, func(t *testing.T) {
			root, active, r, state := setupRecreateFS(t)
			old, err := os.Stat(active)
			recreateMust(t, err)
			var exchange = exchangeRootfs
			if fault.fail == "exchange" {
				exchangeRootfs = func(string, string) error { return errRecreateInjected }
				t.Cleanup(func() { exchangeRootfs = exchange })
			}
			r.fail = fault.fail
			// Match the incoming shadow install, not the initial source read.
			switch fault.fail {
			case "/etc/shadow":
				r.fail = "sudo install -m 0640"
			case "poweroff":
				if _, err := os.Stat(nshelper.MachineHelperPath); err == nil {
					r.fail = nshelper.MachineHelperPath + " stop"
				}
			}
			err = recreateCmd.RunE(recreateCmd, nil)
			if !errors.Is(err, errRecreateInjected) {
				t.Fatalf("recreate should fail for this fault, got %v\n%v", err, r.calls)
			}
			if !fault.beforeStop && !strings.Contains(err.Error(), "The old container is stopped; run 'intuneme start'") {
				t.Errorf("failure after stop did not explain how to restart: %v", err)
			}
			if r.running != fault.beforeStop {
				t.Fatalf("running=%v after fault; want %v", r.running, fault.beforeStop)
			}
			current, err := os.Stat(active)
			recreateMust(t, err)
			if !os.SameFile(current, old) {
				t.Fatal("failed recreate published a replacement")
			}
			for name, content := range state {
				assertState(t, active, name, content)
			}
			if paths, err := filepath.Glob(filepath.Join(root, recreatePrefix+"*")); err != nil || len(paths) != 0 {
				t.Fatalf("normal failure left staged rootfs behind: %v %v", paths, err)
			}
			r.fail, exchangeRootfs = "", exchange
			recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
			assertState(t, active, brokerKey, state[brokerKey])
		})
	}
}

func TestRecreateRecoversAbandonedStaging(t *testing.T) {
	root, active, r, state := setupRecreateFS(t)
	stage, err := os.MkdirTemp(root, recreatePrefix)
	recreateMust(t, err)
	older, err := directoryInode(active)
	recreateMust(t, err)
	staged, err := directoryInode(stage)
	recreateMust(t, err)
	recreateMust(t, writeRecreateTransaction(root, recreateTransaction{active, stage, older, staged}))
	recreateMust(t, os.WriteFile(filepath.Join(stage, "partial-image"), []byte("unfinished"), 0o600))
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry did not discard abandoned stage: %v", err)
	}
	assertState(t, active, brokerKey, state[brokerKey])
	assertState(t, r.stage, brokerKey, state[brokerKey])
}

func TestRecreateWithRootfsSymlinkKeepsAlias(t *testing.T) {
	_, active, r, state := setupRecreateFS(t)
	targetDir := filepath.Join(r.base, "other-disk")
	recreateMust(t, os.Mkdir(targetDir, 0o755))
	target := filepath.Join(targetDir, "installed")
	recreateMust(t, os.Rename(active, target))
	recreateMust(t, os.Symlink(target, active))
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
	link, err := os.Readlink(active)
	if err != nil || link != target || filepath.Dir(r.stage) != targetDir {
		t.Fatalf("recreate did not stage beside symlink target: %s %s %v", link, r.stage, err)
	}
	assertState(t, target, brokerKey, state[brokerKey])
}

func TestRecreateLegacyEmptyRootfsRecoveryDiagnostic(t *testing.T) {
	_, active, r, _ := setupRecreateFS(t)
	recreateMust(t, os.RemoveAll(active))
	recreateMust(t, os.Mkdir(active, 0o755))
	err := recreateCmd.RunE(recreateCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "/tmp/intuneme-broker-backup-") || len(r.calls) != 0 {
		t.Fatalf("legacy retry should direct user to preserve backup without modifying anything: %v, %v", err, r.calls)
	}
}

func TestRecreateRejectsEnrollmentPathThatEscapesRootfs(t *testing.T) {
	_, active, r, state := setupRecreateFS(t)
	store := filepath.Join(active, "etc/microsoft/identity-broker")
	outside := filepath.Join(r.base, "do-not-read")
	recreateMust(t, os.Rename(store, outside))
	recreateMust(t, os.Symlink(outside, store))
	if err := recreateCmd.RunE(recreateCmd, nil); err == nil {
		t.Fatal("unexpected enrollment symlink was silently accepted")
	}
	assertState(t, active, "etc/shadow", state["etc/shadow"])
	assertState(t, active, brokerKey, state[brokerKey])
	if strings.Contains(strings.Join(r.calls, "\n"), "sudo cp ") {
		t.Fatal("copied state through a symlink outside the rootfs")
	}
}

func TestRecreatePreservesDBusMachineIDAlias(t *testing.T) {
	_, active, _, state := setupRecreateFS(t)
	alias := filepath.Join(active, "var/lib/dbus/machine-id")
	recreateMust(t, os.Remove(alias))
	recreateMust(t, os.Symlink("/etc/machine-id", alias))
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
	link, err := os.Readlink(alias)
	if err != nil || link != "/etc/machine-id" {
		t.Fatalf("D-Bus machine ID alias = %s, %v", link, err)
	}
	assertState(t, active, "etc/machine-id", state["etc/machine-id"])
}

func TestRecreateDoesNotDeleteUnrecognizedSibling(t *testing.T) {
	root, active, r, _ := setupRecreateFS(t)
	stage, err := os.MkdirTemp(root, recreatePrefix)
	recreateMust(t, err)
	older, err := directoryInode(active)
	recreateMust(t, err)
	staged, err := directoryInode(stage)
	recreateMust(t, err)
	recreateMust(t, writeRecreateTransaction(root, recreateTransaction{active, stage, older, staged}))
	recreateMust(t, os.Rename(stage, stage+"-moved"))
	recreateMust(t, os.Mkdir(stage, 0o755))
	recreateMust(t, os.WriteFile(filepath.Join(stage, "unrelated"), []byte("guard"), 0o600))
	if err := recreateCmd.RunE(recreateCmd, nil); err == nil || len(r.calls) != 0 {
		t.Fatalf("mismatched inode did not stop recreation before host changes: %v %v", err, r.calls)
	}
	assertState(t, stage, "unrelated", "guard")
}

func useRootfsExchange(t *testing.T, wrap func(real func(string, string) error, active, sibling string) error) {
	t.Helper()
	real := exchangeRootfs
	exchangeRootfs = func(active, sibling string) error { return wrap(real, active, sibling) }
	t.Cleanup(func() { exchangeRootfs = real })
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s still exists or could not be checked: %v", path, err)
	}
}

func TestRecreateChannelChange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		blockSave bool
	}{
		{name: "save after exchange"},
		{name: "failed save restores the old rootfs", blockSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, active, r, state := setupRecreateFS(t)
			old, err := os.Stat(active)
			recreateMust(t, err)
			cfgPath := filepath.Join(root, "config.toml")
			oldConfig, err := os.Stat(cfgPath)
			recreateMust(t, err)
			original, err := os.ReadFile(cfgPath)
			recreateMust(t, err)
			flag := recreateCmd.Flags().Lookup("insiders")
			wasChanged, wasInsiders := flag.Changed, insidersRecreate
			t.Cleanup(func() { flag.Changed, insidersRecreate = wasChanged, wasInsiders })
			recreateMust(t, recreateCmd.Flags().Set("insiders", "true"))

			checked := false
			previousConfig := cfgPath + ".before-fault"
			useRootfsExchange(t, func(real func(string, string) error, active, sibling string) error {
				if !checked {
					checked = true
					cfg, err := config.Load(root)
					recreateMust(t, err)
					if cfg.Insiders {
						t.Fatal("channel changed before publication")
					}
					if err := real(active, sibling); err != nil {
						return err
					}
					if tc.blockSave {
						// A directory at the destination fails the real SaveAtomic
						// rename, including as root.
						recreateMust(t, os.Rename(cfgPath, previousConfig))
						recreateMust(t, os.Mkdir(cfgPath, 0o700))
					}
					return nil
				}
				return real(active, sibling)
			})
			err = recreateCmd.RunE(recreateCmd, nil)
			if !checked {
				t.Fatalf("recreate did not reach the exchange: %v", err)
			}
			if !tc.blockSave {
				recreateMust(t, err)
				cfg, err := config.Load(root)
				recreateMust(t, err)
				if !cfg.Insiders {
					t.Fatal("recreate --insiders did not persist the new channel")
				}
				committed, err := os.Stat(cfgPath)
				recreateMust(t, err)
				if os.SameFile(oldConfig, committed) {
					t.Fatal("channel update rewrote config.toml in place")
				}
				previous, err := os.Stat(r.stage)
				recreateMust(t, err)
				if !os.SameFile(previous, old) {
					t.Fatal("successful channel change did not retain the original rootfs")
				}
				return
			}

			var renameErr *os.LinkError
			if !errors.As(err, &renameErr) || renameErr.Op != "rename" || renameErr.New != cfgPath ||
				!strings.Contains(err.Error(), "rootfs exchange undone") {
				t.Fatalf("recreate should report rollback after the config rename fails, got %v", err)
			}
			current, err := os.Stat(active)
			recreateMust(t, err)
			if !os.SameFile(current, old) {
				t.Fatal("failed config save left the replacement active")
			}
			assertState(t, active, brokerKey, state[brokerKey])
			assertState(t, root, filepath.Base(previousConfig), string(original))
			assertAbsent(t, r.stage)
			assertAbsent(t, filepath.Join(root, recreateRecord))
			files, err := filepath.Glob(filepath.Join(root, ".intuneme-config-*"))
			recreateMust(t, err)
			if len(files) != 0 {
				t.Fatalf("failed save leaked temporary config: %v", files)
			}
		})
	}
}
