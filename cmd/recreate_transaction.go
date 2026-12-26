package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/frostyard/intuneme/internal/runner"
	"golang.org/x/sys/unix"
)

const (
	recreateRecord = "recreate-transaction.json"
	recreatePrefix = "intuneme-recreate-"
)

// Lock the data directory itself: no lockfile to go stale or unlink, and no
// writes before the image signature check. All CLI operations that replace,
// boot or destroy the rootfs must exclude an in-flight recreate for this root.
func lockContainer(root string) (func(), error) {
	f, err := os.Open(root)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("cannot lock container data directory %s (is another lifecycle command running?): %w", root, err)
	}
	return func() { _ = f.Close() }, nil
}

// A synced record distinguishes an abandoned extraction from the previous
// rootfs even if interrupted immediately after the exchange. Store inode
// numbers (stable across reboot), not device numbers (which can change).
// Both paths must be siblings on the same filesystem to exchange them.
type recreateTransaction struct {
	Active, Sibling    string
	OldInode, NewInode uint64
}

func directoryInode(path string) (uint64, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if !fi.IsDir() {
		return 0, fmt.Errorf("not a directory: %s", path)
	}
	return fi.Sys().(*syscall.Stat_t).Ino, nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

func writeRecreateTransaction(root string, tx recreateTransaction) error {
	f, err := os.CreateTemp(root, ".recreate-record-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	err = json.NewEncoder(f).Encode(tx)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(root, recreateRecord)); err != nil {
		return err
	}
	return syncDir(root)
}

// readRecreateTransaction does not authorize removal from the record alone.
// The configured path and both directory inodes must agree with the record.
func readRecreateTransaction(root, active string) (recreateTransaction, bool, error) {
	var tx recreateTransaction
	path := filepath.Join(root, recreateRecord)
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return tx, false, nil
	}
	if err != nil {
		return tx, false, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return tx, false, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 16384 {
		return tx, false, fmt.Errorf("invalid recreate record type or size at %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 16384))
	if err != nil {
		return tx, false, err
	}
	if err := json.Unmarshal(data, &tx); err != nil {
		return tx, false, fmt.Errorf("read %s: %w", path, err)
	}
	if active != tx.Active || filepath.Clean(tx.Sibling) != tx.Sibling ||
		filepath.Dir(tx.Sibling) != filepath.Dir(active) || !strings.HasPrefix(filepath.Base(tx.Sibling), recreatePrefix) ||
		tx.Sibling == active || tx.OldInode == 0 || tx.NewInode == 0 || tx.OldInode == tx.NewInode {
		return tx, false, fmt.Errorf("recreate record %s does not match this rootfs; leaving both paths alone", path)
	}
	current, err := directoryInode(active)
	if err != nil {
		return tx, false, err
	}
	sibling, err := directoryInode(tx.Sibling)
	if errors.Is(err, os.ErrNotExist) && (current == tx.NewInode || current == tx.OldInode) {
		// A previous cleanup finished deleting the directory but not the record.
		return recreateTransaction{}, false, os.Remove(path)
	}
	if err != nil {
		return tx, false, err
	}
	switch {
	case current == tx.OldInode && sibling == tx.NewInode:
		return tx, false, nil
	case current == tx.NewInode && sibling == tx.OldInode:
		return tx, true, nil
	default:
		return tx, false, fmt.Errorf("recreate directory identities do not match %s; leaving both paths alone", path)
	}
}

func discardRecreateSibling(r runner.Runner, root, active string, allowPrevious bool) error {
	tx, published, err := readRecreateTransaction(root, active)
	if err != nil || tx.Sibling == "" || (published && !allowPrevious) {
		return err
	}
	parent := filepath.Dir(tx.Sibling)
	// Persist the name exchange before allowing deletion of either directory.
	if err := syncDir(parent); err != nil {
		return err
	}
	if out, err := removeRootfs(r, root, tx.Sibling); err != nil {
		return fmt.Errorf("cleanup of %s failed: %w: %s", tx.Sibling, err, out)
	}
	if err := syncDir(parent); err != nil {
		return err
	}
	return os.Remove(filepath.Join(root, recreateRecord))
}

func cleanRecreateSibling(r runner.Runner, root, rootfs string) error {
	if _, err := os.Lstat(filepath.Join(root, recreateRecord)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	active, err := filepath.EvalSymlinks(rootfs)
	if err != nil {
		return err
	}
	return discardRecreateSibling(r, root, active, true)
}

// A two-step rename would leave no active rootfs if the host rebooted between
// steps. Same-parent exchange needs no sudo and cannot fall back to copying.
var exchangeRootfs = func(active, sibling string) error {
	return unix.Renameat2(unix.AT_FDCWD, active, unix.AT_FDCWD, sibling, unix.RENAME_EXCHANGE)
}
