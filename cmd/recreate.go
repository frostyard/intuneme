package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/broker"
	"github.com/frostyard/intuneme/internal/config"
	"github.com/frostyard/intuneme/internal/nspawn"
	"github.com/frostyard/intuneme/internal/provision"
	"github.com/frostyard/intuneme/internal/puller"
	"github.com/frostyard/intuneme/internal/runner"
	pkgversion "github.com/frostyard/intuneme/internal/version"
	"github.com/frostyard/std/reporter"
	"github.com/spf13/cobra"
)

var insidersRecreate bool
var tmpDirRecreate string
var skipSignatureRecreate bool

// newRecreateRunner is the runner recreate uses. A test replaces it to prove
// that a failed signature check runs no host command.
var newRecreateRunner = func() runner.Runner { return &runner.SystemRunner{} }

// The ownership check is real in production and replaced by rootless tests.
var verifyRecreateRootfs = puller.VerifyRootOwned

var recreateCmd = &cobra.Command{
	Use:   "recreate",
	Short: "Recreate the container with a fresh image, preserving enrollment state",
	RunE: func(cmd *cobra.Command, args []string) error {
		r := newRecreateRunner()
		root := rootDir
		if root == "" {
			var err error
			root, err = config.DefaultRoot()
			if err != nil {
				return err
			}
		}

		if !clix.DryRun {
			unlock, err := lockContainer(root)
			if err != nil {
				return err
			}
			defer unlock()
		}

		cfg, err := config.Load(root)
		if err != nil {
			return err
		}

		// Resolve the container host name before the dry-run return, before
		// sudo, stopping or staging, so a bad hostname cannot change an
		// existing container.
		hostHostname, _ := os.Hostname()
		containerHostname, err := cfg.ContainerHostname(hostHostname)
		if err != nil {
			return err
		}

		// Verify initialized
		if _, err := os.Stat(cfg.RootfsPath); err != nil {
			return fmt.Errorf("not initialized — run 'intuneme init' first")
		}

		// Warn, also in dry-run, when the new host name differs from the one
		// recorded in the current rootfs.
		warnIfHostnameChanges(rep, cfg.RootfsPath, containerHostname)

		u, err := user.Current()
		if err != nil {
			return fmt.Errorf("get current user: %w", err)
		}

		if clix.DryRun {
			rep.Message("[dry-run] Would check the image signature against ubuntu-intune/cosign.pub")
			rep.Message("[dry-run] Would pull and provision a sibling of %s with hostname %s", cfg.RootfsPath, containerHostname)
			rep.Message("[dry-run] Would stop container (if running)")
			rep.Message("[dry-run] Would copy the password hash and enrollment state from the stopped rootfs")
			rep.Message("[dry-run] Would exchange the rootfs directories and retain the previous one until start succeeds")
			return nil
		}

		// Resolve the channel and check the image signature here, after the
		// dry-run return and before sudo, staging or stopping the container.
		// An image that does not verify must leave the running container and its
		// enrollment untouched.
		insiders := cfg.Insiders
		if cmd.Flags().Changed("insiders") {
			insiders = insidersRecreate
		}
		image := pkgversion.ImageRef(insiders)
		pullRef, err := resolvePullRef(cmd.Context(), image, skipSignatureRecreate)
		if err != nil {
			return err
		}
		p, err := puller.Detect(r)
		if err != nil {
			return err
		}

		return recreateRootfs(r, p, cfg, root, u.Username, containerHostname, pullRef, cmd.Flags().Changed("insiders"), insiders)
	},
}

func recreateRootfs(r runner.Runner, p puller.Puller, cfg *config.Config, root, username, hostname, pullRef string, switchChannel, insiders bool) (err error) {
	active, err := filepath.EvalSymlinks(cfg.RootfsPath)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// Recheck the resolved target too: a final symlink is supported, but its
	// target (what we actually exchange and later delete) must also be safe.
	if err := config.ValidateRootfsPath(active, root, home); err != nil {
		return err
	}
	oldInode, err := directoryInode(active)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(active)
	if err != nil {
		return fmt.Errorf("inspect existing rootfs: %w", err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("rootfs %s is empty; an older recreate may have removed it. Preserve any /tmp/intuneme-broker-backup-* directory now, before rebooting. See the upgrading guide for recovery limits", active)
	}

	tx, published, err := readRecreateTransaction(root, active)
	if err != nil {
		return err
	}
	if published {
		return fmt.Errorf("previous rootfs is still at %s; run 'intuneme stop' if the container is running, then run 'intuneme start' successfully before recreating again", tx.Sibling)
	}

	rep.Message("Recreate needs space for both root filesystems. If space runs out, the current rootfs will not be replaced.")
	rep.Message("Checking sudo credentials...")
	if err := nspawn.ValidateSudo(r); err != nil {
		return fmt.Errorf("sudo authentication failed: %w", err)
	}
	if err := discardRecreateSibling(r, root, active, false); err != nil {
		return err
	}

	parent := filepath.Dir(active)
	stage, err := os.MkdirTemp(parent, recreatePrefix)
	if err != nil {
		return fmt.Errorf("create sibling of the rootfs: %w", err)
	}
	newInode, err := directoryInode(stage)
	if err != nil {
		_ = os.Remove(stage)
		return fmt.Errorf("inspect new rootfs directory %s: %w", stage, err)
	}
	if newInode == oldInode {
		_ = os.Remove(stage)
		return fmt.Errorf("new rootfs directory %s has the same inode number as the current rootfs", stage)
	}
	tx = recreateTransaction{Active: active, Sibling: stage, OldInode: oldInode, NewInode: newInode}
	if err := syncDir(parent); err != nil {
		_ = os.Remove(stage)
		return fmt.Errorf("sync sibling directory entry: %w", err)
	}
	if err := writeRecreateTransaction(root, tx); err != nil {
		_ = os.Remove(stage)
		return fmt.Errorf("record staged rootfs: %w", err)
	}
	defer func() {
		// If the exchange took place this leaves the previous rootfs alone.
		if err := discardRecreateSibling(r, root, active, false); err != nil {
			rep.Warning("Cannot clean up the staged rootfs: %v", err)
		}
	}()

	rep.Message("Pulling and extracting OCI image %s (via %s)...", pullRef, p.Name())
	if err := os.Chmod(stage, 0o755); err != nil {
		return fmt.Errorf("set initial rootfs mode: %w", err)
	}
	if err := p.PullAndExtract(r, pullRef, stage, tmpDirRecreate); err != nil {
		return err
	}
	if err := verifyRecreateRootfs(stage); err != nil {
		return err
	}
	if err := puller.ReconcileRootfs(r, stage); err != nil {
		return err
	}
	if err := provision.ProvisionRootfs(r, rep, stage, username, os.Getuid(), os.Getgid(), hostname); err != nil {
		return err
	}

	if err := stopForRecreate(r, cfg, root); err != nil {
		return err
	}
	oldRootfsActive := true
	defer func() {
		if err != nil && oldRootfsActive {
			err = fmt.Errorf("%w. The old container is stopped; run 'intuneme start' to boot the active rootfs", err)
		}
	}()
	rep.Message("Preserving the container password and enrollment state...")
	shadowLine, err := provision.BackupShadowEntry(r, active, username)
	if err != nil {
		return fmt.Errorf("read existing password hash: %w", err)
	}
	if err := provision.RestoreShadowEntry(r, stage, shadowLine); err != nil {
		return fmt.Errorf("restore password hash: %w", err)
	}
	if err := provision.RestoreEnrollment(r, active, stage); err != nil {
		return fmt.Errorf("restore enrollment state: %w", err)
	}
	if out, err := r.Run("sudo", "sync", "-f", "--", stage); err != nil {
		return fmt.Errorf("sync replacement rootfs: %w: %s", err, out)
	}
	current, err := filepath.EvalSymlinks(cfg.RootfsPath)
	if err != nil || current != active {
		return fmt.Errorf("configured rootfs changed while staging %s", stage)
	}
	if record, published, err := readRecreateTransaction(root, active); err != nil {
		return fmt.Errorf("check staged rootfs before publication: %w", err)
	} else if published || record != tx {
		return errors.New("staged rootfs changed before publication")
	}
	if err := exchangeRootfs(active, stage); err != nil {
		return fmt.Errorf("atomically replace rootfs (requires a writable parent and filesystem supporting rename exchange): %w", err)
	}
	oldRootfsActive = false
	if switchChannel {
		cfg.Insiders = insiders
		if err := cfg.SaveAtomic(root); err != nil {
			if rollbackErr := exchangeRootfs(active, stage); rollbackErr != nil {
				return fmt.Errorf("could not save image channel or undo the exchange; previous rootfs kept at %s: %w", stage, errors.Join(err, rollbackErr))
			}
			oldRootfsActive = true
			return fmt.Errorf("save image channel (rootfs exchange undone): %w", err)
		}
	}
	if err := syncDir(parent); err != nil {
		return fmt.Errorf("replacement installed but could not sync the exchange; previous rootfs kept at %s: %w", stage, err)
	}
	if switchChannel {
		if err := syncDir(root); err != nil {
			return fmt.Errorf("replacement installed but could not sync the channel change; previous rootfs kept at %s: %w", stage, err)
		}
	}
	rep.Message("Container recreated. Previous rootfs kept at %s until a successful start. Run 'intuneme start' to boot.", stage)
	return nil
}

func stopForRecreate(r runner.Runner, cfg *config.Config, root string) error {
	running, err := recreateMachineRunning(r, cfg.MachineName)
	if err != nil || !running {
		return err
	}
	if cfg.BrokerProxy {
		broker.StopByPIDFile(filepath.Join(root, "broker-proxy.pid"))
		rep.Message("Broker proxy stopped.")
	}
	rep.Message("Stopping container...")
	if err := nspawn.StopAndWait(r, cfg.MachineName, nspawn.DefaultStopPoll, nspawn.DefaultStopAttempts); err != nil {
		return fmt.Errorf("failed to stop container: %w", err)
	}
	// IsRunning (used by StopAndWait) treats any machinectl error as stopped.
	// Here a bus failure must never authorize reading or exchanging the rootfs.
	running, err = recreateMachineRunning(r, cfg.MachineName)
	if err != nil {
		return err
	}
	if running {
		return errors.New("container still registered after stop")
	}
	rep.Message("Container stopped.")
	return nil
}

func recreateMachineRunning(r runner.Runner, machine string) (bool, error) {
	out, err := r.Run("machinectl", "list", "--no-legend", "--no-pager")
	if err != nil {
		return false, fmt.Errorf("cannot confirm container state: %w: %s", err, out)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == machine {
			return true, nil
		}
	}
	return false, nil
}

// containerHostnameFromRootfs returns the container host name recorded in
// <rootfs>/etc/hostname, trimmed of surrounding whitespace. It returns "" when
// the file cannot be read or holds nothing, because an unreadable or empty file
// must never block recreate.
func containerHostnameFromRootfs(rootfsPath string) string {
	data, err := os.ReadFile(filepath.Join(rootfsPath, "etc", "hostname"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// warnIfHostnameChanges warns when the rootfs about to be replaced carries a
// container host name other than newName. Intune shows the container host
// name as the device name, so such a change can surface in the tenant as a
// renamed or new device after the enrollment state is restored.
func warnIfHostnameChanges(rep reporter.Reporter, rootfsPath, newName string) {
	old := containerHostnameFromRootfs(rootfsPath)
	if old == "" || old == newName {
		return
	}
	rep.Warning("Container hostname changes from %q to %q. Intune can show this as a renamed or new device.", old, newName)
}

func init() {
	recreateCmd.Flags().BoolVar(&insidersRecreate, "insiders", false, "switch to the insiders channel container image")
	recreateCmd.Flags().StringVar(&tmpDirRecreate, "tmp-dir", "", "directory for temporary files during image extraction (default: system temp dir)")
	recreateCmd.Flags().BoolVar(&skipSignatureRecreate, "insecure-skip-signature-check", false, "skip the cosign signature check of the container image (not recommended)")
	rootCmd.AddCommand(recreateCmd)
}
