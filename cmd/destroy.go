package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/broker"
	"github.com/frostyard/intuneme/internal/config"
	"github.com/frostyard/intuneme/internal/nspawn"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/frostyard/intuneme/internal/sudoers"
	"github.com/frostyard/intuneme/internal/udev"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

var destroyAll bool

// Tests replace the runner to restrict destructive operations to fixture paths.
var newDestroyRunner = func() runner.Runner { return &runner.SystemRunner{} }

var destroyCmd = &cobra.Command{
	Use:   "destroy",
	Short: "Remove the container and clean up enrollment state",
	Long: `Remove the container and clean up enrollment state.

By default, removes the rootfs, udev rules, polkit rule, and sudoers rule,
and cleans Intune enrollment state from ~/Intune. Other files in ~/Intune
(Downloads, Edge profile) are preserved. Cleanup skips entries with symlinked
parents, including a symlinked ~/Intune, and warns about each skipped or failed
entry.

With --all, additionally removes the GNOME extension, polkit policy action,
D-Bus broker service file, the ~/Intune directory, and the intuneme data root
(default ~/.local/share/intuneme). If ~/Intune is a symlink, --all removes only
the link and warns with the target path left untouched. If cleanup is incomplete,
it reports that instead of a full success.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		r := newDestroyRunner()
		root := rootDir
		if root == "" {
			var err error
			root, err = config.DefaultRoot()
			if err != nil {
				return err
			}
		}

		cfg, err := config.Load(root)
		if err != nil {
			return err
		}

		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("cannot determine home directory: %w", err)
		}
		if !filepath.IsAbs(home) {
			return fmt.Errorf("home directory is not an absolute path: %q", home)
		}
		intuneHome := filepath.Join(home, "Intune")

		if clix.DryRun {
			if cfg.BrokerProxy {
				rep.Message("[dry-run] Would stop broker proxy")
			}
			if cfg.NotifyProxy {
				rep.Message("[dry-run] Would stop notify proxy")
			}
			if cfg.ScreencastProxy {
				rep.Message("[dry-run] Would stop screencast proxy")
			}
			if nspawn.IsRunning(r, cfg.MachineName) {
				rep.Message("[dry-run] Would stop container %s", cfg.MachineName)
			}
			rep.Message("[dry-run] Would remove udev rules")
			rep.Message("[dry-run] Would remove polkit rule")
			rep.Message("[dry-run] Would remove rootfs at %s", cfg.RootfsPath)
			if destroyAll {
				rep.Message("[dry-run] Would disable and remove GNOME extension")
				rep.Message("[dry-run] Would remove polkit policy action")
				rep.Message("[dry-run] Would remove D-Bus broker service file")
				cleanDestroyIntuneHome(intuneHome, true)
				rep.Message("[dry-run] Would remove %s entirely", root)
			} else {
				cleanDestroyEnrollment(home, true)
			}
			return nil
		}

		unlock, err := lockContainer(root)
		if err != nil {
			return err
		}
		defer unlock()

		// Stop broker proxy first so host apps get clean errors.
		if cfg.BrokerProxy {
			pidPath := filepath.Join(root, "broker-proxy.pid")
			broker.StopByPIDFile(pidPath)
		}
		if cfg.NotifyProxy {
			pidPath := filepath.Join(root, "notify-proxy.pid")
			broker.StopByPIDFile(pidPath)
		}
		if cfg.ScreencastProxy {
			pidPath := filepath.Join(root, "screencast-proxy.pid")
			broker.StopByPIDFile(pidPath)
		}

		// Stop if running
		if nspawn.IsRunning(r, cfg.MachineName) {
			rep.Message("Stopping running container...")
			if err := nspawn.StopAndWait(r, cfg.MachineName, nspawn.DefaultStopPoll, nspawn.DefaultStopAttempts); err != nil {
				return fmt.Errorf("failed to stop container: %w", err)
			}
		}

		// Destroy intentionally deletes both generations; never orphan a
		// retained rootfs containing enrollment credentials.
		if err := cleanRecreateSibling(r, root, cfg.RootfsPath); err != nil {
			return fmt.Errorf("remove recreate sibling: %w", err)
		}

		incomplete := false
		warnIncomplete := func(format string, args ...any) {
			rep.Warning(format, args...)
			incomplete = true
		}

		// Remove udev rules and hotplug artifacts.
		if err := udev.Remove(r); err != nil {
			warnIncomplete("Failed to remove udev artifacts: %v", err)
		}

		// Remove polkit rule installed by init.
		if _, err := r.Run("sudo", "rm", "-f", "/etc/polkit-1/rules.d/50-intuneme.rules"); err != nil {
			warnIncomplete("Failed to remove polkit rule: %v", err)
		}

		// Remove sudoers rule installed by init.
		if err := sudoers.Remove(r); err != nil {
			warnIncomplete("Failed to remove sudoers rule and helpers: %v", err)
		}

		// Remove rootfs with sudo (owned by root after nspawn use)
		rep.Message("Removing %s...", root)
		out, err := removeRootfs(r, root, cfg.RootfsPath)
		if err != nil {
			return fmt.Errorf("rm rootfs failed: %w\n%s", err, out)
		}

		if err := os.Remove(filepath.Join(root, "config.toml")); err != nil && !errors.Is(err, os.ErrNotExist) {
			warnIncomplete("Failed to remove config: %v", err)
		}

		if destroyAll {
			// --all: remove all intuneme artifacts from the host.

			// Disable and remove GNOME extension (best-effort: GNOME may not be running).
			_ = r.RunAttached("gnome-extensions", "disable", extensionUUID)
			extDir := filepath.Join(home, ".local", "share", "gnome-shell", "extensions", extensionUUID)
			if err := os.RemoveAll(extDir); err != nil {
				warnIncomplete("Failed to remove GNOME extension %q: %v", extDir, err)
			}

			// Remove polkit policy action installed by extension install.
			if _, err := r.Run("sudo", "rm", "-f", "/etc/polkit-1/actions/org.frostyard.intuneme.policy"); err != nil {
				warnIncomplete("Failed to remove polkit policy action: %v", err)
			}

			// Remove D-Bus service activation file.
			dbusPath := broker.DBusServiceFilePath()
			if err := os.Remove(dbusPath); err != nil && !os.IsNotExist(err) {
				warnIncomplete("Failed to remove D-Bus service file %q: %v", dbusPath, err)
			}

			if !cleanDestroyIntuneHome(intuneHome, false) {
				incomplete = true
			}

			// Remove data root directory entirely (rootfs already removed above).
			if err := os.RemoveAll(root); err != nil {
				warnIncomplete("Failed to remove %q: %v", root, err)
			}
		} else {
			if !cleanDestroyEnrollment(home, false) && !incomplete {
				rep.Message("Container rootfs removed; enrollment cleanup incomplete.")
				return nil
			}
		}

		if incomplete {
			rep.Message("Container rootfs removed; cleanup incomplete.")
		} else {
			rep.Message("Destroyed.")
		}
		return nil
	},
}

func cleanDestroyIntuneHome(path string, dryRun bool) bool {
	// Read just the link text, never resolving or inspecting the target.
	target, err := os.Readlink(path)
	switch {
	case err == nil:
		if !filepath.IsAbs(target) {
			// Don't clean away '..': it may come after another symlink.
			target = strings.TrimSuffix(filepath.Dir(path), string(filepath.Separator)) + string(filepath.Separator) + target
		}
		if dryRun {
			rep.Warning("[dry-run] Would unlink %q and leave target %q untouched", path, target)
		} else {
			if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				rep.Warning("Failed to unlink %q: %v", path, err)
			}
			rep.Warning("Left symlink target %q untouched (from %q)", target, path)
		}
		return false
	case !errors.Is(err, unix.EINVAL) && !errors.Is(err, os.ErrNotExist):
		if dryRun {
			rep.Warning("[dry-run] Would skip removing %q: %v", path, err)
		} else {
			rep.Warning("Skipped removing %q: %v", path, err)
		}
		return false
	}

	if dryRun {
		rep.Message("[dry-run] Would remove ~/Intune (only the link if it is a symlink)")
		return true
	}
	// RemoveAll never follows a symlink at the entry or inside it.
	if err := os.RemoveAll(path); err != nil {
		rep.Warning("Failed to remove %q: %v", path, err)
		return false
	}
	return true
}

func cleanDestroyEnrollment(home string, dryRun bool) bool {
	complete := true
	for _, path := range []string{
		"Intune/.config/intune",
		"Intune/.local/share/intune",
		"Intune/.local/share/intune-portal",
		"Intune/.local/share/keyrings",
		"Intune/.local/state/microsoft-identity-broker",
		"Intune/.cache/intune-portal",
	} {
		if !cleanEnrollmentPath(home, path, dryRun) {
			complete = false
		}
	}
	return complete
}

func cleanEnrollmentPath(home, path string, dryRun bool) bool {
	fullPath := filepath.Join(home, path)
	skip := func(err error) bool {
		if errors.Is(err, unix.ENOENT) {
			return true // Nothing to clean.
		}
		if dryRun {
			rep.Warning("[dry-run] Would skip enrollment cleanup for %q: %v", fullPath, err)
		} else {
			rep.Warning("Skipped enrollment cleanup for %q: %v", fullPath, err)
		}
		return false
	}

	fd, err := openEnrollmentParent(home, filepath.Dir(path))
	if err != nil {
		return skip(err)
	}
	defer func() { _ = unix.Close(fd) }()
	entry := filepath.Base(path)
	var st unix.Stat_t
	if err := unix.Fstatat(fd, entry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return skip(err)
	}
	if dryRun {
		rep.Message("[dry-run] Would attempt to remove enrollment entry %q", fullPath)
		return true
	}

	if clix.Verbose {
		rep.Message("Cleaning %q...", fullPath)
	}
	// Remove relative to the open parent. RemoveAll unlinks symlinks at
	// the entry itself or inside its subtree without touching their targets.
	if err := os.RemoveAll(fmt.Sprintf("/proc/self/fd/%d/%s", fd, entry)); err != nil {
		rep.Warning("Failed enrollment cleanup for %q: %v", fullPath, err)
		return false
	}
	return true
}

// Open each parent below HOME without following symlinks.
func openEnrollmentParent(home, parent string) (int, error) {
	const dirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := unix.Open(home, dirFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("open home directory %q: %w", home, err)
	}
	openedPath := home
	for _, part := range strings.Split(parent, string(filepath.Separator)) {
		openedPath = filepath.Join(openedPath, part)
		next, err := unix.Openat(fd, part, dirFlags|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("open parent %q without following symlinks: %w", openedPath, err)
		}
		fd = next
	}
	return fd, nil
}

func init() {
	destroyCmd.Flags().BoolVar(&destroyAll, "all", false, "also remove the GNOME extension, D-Bus service, data root, and ~/Intune (only the link if symlinked)")
	rootCmd.AddCommand(destroyCmd)
}
