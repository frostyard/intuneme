package provision

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/frostyard/intuneme/internal/runner"
	"github.com/frostyard/intuneme/internal/sudo"
)

// enrollmentPaths are the system-side stores. User-side state is already on
// the bind-mounted ~/Intune home. See docs/design/container-lifecycle.md for
// the published package layout these paths come from.
var enrollmentPaths = []struct {
	path string
	dir  bool
}{
	{"etc/microsoft/identity-broker", true},
	{"var/lib/microsoft-identity-device-broker", true},
	{"var/lib/intune", true},
	{"etc/machine-id", false},
	{"var/lib/dbus/machine-id", false},
}

// inspectEnrollmentPath checks each component without following symlinks.
// Absence is optional; permission, I/O or type errors are not. The only
// allowed link is D-Bus's standard alias for the in-container /etc/machine-id.
func inspectEnrollmentPath(rootfs, rel string, dir bool) (bool, error) {
	parts := strings.Split(rel, "/")
	path := rootfs
	for i, part := range parts {
		path = filepath.Join(path, part)
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if i < len(parts)-1 || dir {
			if !fi.IsDir() {
				return false, fmt.Errorf("expected a directory at %s", path)
			}
		} else if !fi.Mode().IsRegular() {
			if rel == "var/lib/dbus/machine-id" && fi.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				if err != nil {
					return false, err
				}
				if target == "/etc/machine-id" || target == "../../../etc/machine-id" {
					continue
				}
			}
			return false, fmt.Errorf("expected a regular file at %s", path)
		}
	}
	return true, nil
}

// RestoreEnrollment copies the stopped rootfs's system state directly to the
// disposable replacement. -T prevents nesting when a package already ships
// the directory. Request xattr preservation explicitly: -a alone suppresses
// failures preserving xattrs. No state or credentials are staged in /tmp.
func RestoreEnrollment(r runner.Runner, oldRootfs, newRootfs string) error {
	for _, state := range enrollmentPaths {
		present, err := inspectEnrollmentPath(oldRootfs, state.path, state.dir)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		if _, err := inspectEnrollmentPath(newRootfs, state.path, state.dir); err != nil {
			return err
		}
		src, dst := filepath.Join(oldRootfs, state.path), filepath.Join(newRootfs, state.path)
		if out, err := r.Run("sudo", "mkdir", "-p", "--", filepath.Dir(dst)); err != nil {
			return fmt.Errorf("restore %s parent: %w: %s", state.path, err, out)
		}
		if out, err := r.Run("sudo", "cp", "-aT", "--preserve=xattr", "--remove-destination", "--", src, dst); err != nil {
			return fmt.Errorf("restore %s: %w: %s", state.path, err, out)
		}
	}
	return nil
}

// BackupShadowEntry reads the shadow file from the rootfs and returns the
// full line for the given username. This preserves the password hash so it
// can be restored after re-provisioning. Uses sudo because the rootfs shadow
// file is owned by root after nspawn use.
func BackupShadowEntry(r runner.Runner, rootfs, username string) (string, error) {
	if _, err := inspectEnrollmentPath(rootfs, "etc/shadow", false); err != nil {
		return "", err
	}
	data, err := r.Run("sudo", "cat", "--", filepath.Join(rootfs, "etc", "shadow"))
	if err != nil {
		return "", fmt.Errorf("read shadow: %w", err)
	}
	for line := range strings.SplitSeq(strings.TrimRight(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		if name == username {
			return line, nil
		}
	}
	return "", fmt.Errorf("user %q not found in shadow file", username)
}

// RestoreShadowEntry reads the new rootfs shadow file, replaces the line
// for the user extracted from shadowLine, and writes it back via sudo.
func RestoreShadowEntry(r runner.Runner, rootfs, shadowLine string) error {
	username, _, _ := strings.Cut(shadowLine, ":")

	shadowPath := filepath.Join(rootfs, "etc", "shadow")
	if _, err := inspectEnrollmentPath(rootfs, "etc/shadow", false); err != nil {
		return err
	}
	data, err := r.Run("sudo", "cat", "--", shadowPath)
	if err != nil {
		return fmt.Errorf("read shadow: %w", err)
	}

	lines := strings.Split(string(data), "\n")
	found := false
	for i, line := range lines {
		name, _, _ := strings.Cut(line, ":")
		if name == username {
			lines[i] = shadowLine
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("user %q not found in new shadow file", username)
	}

	return sudo.WriteFile(r, shadowPath, []byte(strings.Join(lines, "\n")), 0640)
}
