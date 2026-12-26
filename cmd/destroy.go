package cmd

import (
	"fmt"
	"os"
	"path/filepath"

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
	Short: "Remove the container rootfs and all state",
	Long: `Remove the container rootfs and all state.

By default, removes the rootfs, udev rules, polkit rule, sudoers rule, and
Intune enrollment state from ~/Intune. Other files in ~/Intune (Downloads,
Edge profile) are preserved.

With --all, additionally removes the GNOME extension, polkit policy action,
D-Bus broker service file, the ~/Intune directory, and the intuneme data root
directory (default ~/.local/share/intuneme) entirely — a full uninstall of all
intuneme artifacts.`,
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
				rep.Message("[dry-run] Would remove ~/Intune entirely")
				rep.Message("[dry-run] Would remove %s entirely", root)
			} else {
				rep.Message("[dry-run] Would clean Intune state from ~/Intune")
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

		// Remove udev rules and hotplug artifacts.
		if err := udev.Remove(r); err != nil {
			rep.Message("Warning: failed to remove udev rules: %v", err)
		}

		// Remove polkit rule installed by init.
		if _, err := r.Run("sudo", "rm", "-f", "/etc/polkit-1/rules.d/50-intuneme.rules"); err != nil {
			rep.Message("Warning: failed to remove polkit rule: %v", err)
		}

		// Remove sudoers rule installed by init.
		sudoers.Remove(r)

		// Remove rootfs with sudo (owned by root after nspawn use)
		rep.Message("Removing %s...", root)
		out, err := removeRootfs(r, root, cfg.RootfsPath)
		if err != nil {
			return fmt.Errorf("rm rootfs failed: %w\n%s", err, out)
		}

		// Remove config
		_ = os.Remove(fmt.Sprintf("%s/config.toml", root))

		// Clean intune state from ~/Intune (persists via bind mount)
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("cannot determine home directory: %w", err)
		}
		if !filepath.IsAbs(home) {
			return fmt.Errorf("home directory is not an absolute path: %q", home)
		}
		intuneHome := filepath.Join(home, "Intune")

		if destroyAll {
			// --all: remove all intuneme artifacts from the host.

			// Disable and remove GNOME extension (best-effort: GNOME may not be running).
			_ = r.RunAttached("gnome-extensions", "disable", extensionUUID)
			extDir := filepath.Join(home, ".local", "share", "gnome-shell", "extensions", extensionUUID)
			if err := os.RemoveAll(extDir); err != nil {
				rep.Message("Warning: failed to remove GNOME extension: %v", err)
			}

			// Remove polkit policy action installed by extension install.
			if _, err := r.Run("sudo", "rm", "-f", "/etc/polkit-1/actions/org.frostyard.intuneme.policy"); err != nil {
				rep.Message("Warning: failed to remove polkit policy action: %v", err)
			}

			// Remove D-Bus service activation file.
			dbusPath := broker.DBusServiceFilePath()
			if err := os.Remove(dbusPath); err != nil && !os.IsNotExist(err) {
				rep.Message("Warning: failed to remove D-Bus service file: %v", err)
			}

			// Remove ~/Intune entirely.
			if err := os.RemoveAll(intuneHome); err != nil {
				rep.Message("Warning: failed to remove %s: %v", intuneHome, err)
			}

			// Remove data root directory entirely (rootfs already removed with sudo above).
			if err := os.RemoveAll(root); err != nil {
				rep.Message("Warning: failed to remove %s: %v", root, err)
			}
		} else {
			for _, path := range [][]string{
				{".config", "intune"},
				{".local", "share", "intune"},
				{".local", "share", "intune-portal"},
				{".local", "share", "keyrings"},
				{".local", "state", "microsoft-identity-broker"},
				{".cache", "intune-portal"},
			} {
				removeEnrollmentPath(home, path)
			}
		}

		rep.Message("Destroyed.")
		return nil
	},
}

// Open each parent below HOME without following symlinks, then remove the
// listed entry relative to its open parent. RemoveAll does not follow a
// symlink at the entry itself or inside its subtree.
func removeEnrollmentPath(home string, path []string) {
	const dirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC
	fd, err := unix.Open(home, dirFlags, 0)
	if err != nil {
		return
	}
	defer func() { _ = unix.Close(fd) }()
	parents := append([]string{"Intune"}, path[:len(path)-1]...)
	for _, part := range parents {
		next, err := unix.Openat(fd, part, dirFlags|unix.O_NOFOLLOW, 0)
		if err != nil {
			return
		}
		_ = unix.Close(fd)
		fd = next
	}
	if clix.Verbose {
		rep.Message("Cleaning %s...", filepath.Join(home, "Intune", filepath.Join(path...)))
	}
	_ = os.RemoveAll(fmt.Sprintf("/proc/self/fd/%d/%s", fd, path[len(path)-1]))
}

func init() {
	destroyCmd.Flags().BoolVar(&destroyAll, "all", false, "remove all intuneme artifacts including GNOME extension, D-Bus service, and ~/Intune")
	rootCmd.AddCommand(destroyCmd)
}
