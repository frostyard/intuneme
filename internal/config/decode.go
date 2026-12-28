package config

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// Decode fills in Load's defaults, decodes data (the bytes of config.toml, or
// nil when the file is absent) over them and validates the resulting
// rootfs_path. It takes the bytes rather than a path so a caller that already
// holds the file open reports the state it read: Load's own stat ignores errors
// and falls back to the defaults, which is wrong for a check that reports real
// state. A key the data omits keeps the default. An explicit rootfs_path = ""
// is not replaced: ValidateRootfsPath refuses it. An explicit host_uid without
// host_user also disables the host_user default; $USER need not name that UID.
func Decode(root string, data []byte) (*Config, error) {
	defaultRootfs, err := defaultRootfsPath(root)
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		MachineName: "intuneme",
		RootfsPath:  defaultRootfs,
		HostUID:     os.Getuid(),
		HostUser:    os.Getenv("USER"),
	}

	if len(data) > 0 {
		meta, err := toml.Decode(string(data), cfg)
		if err != nil {
			return nil, err
		}
		if meta.IsDefined("host_uid") && !meta.IsDefined("host_user") {
			cfg.HostUser = ""
		}
	}

	// The default is checked too, so a bad data root cannot name a rootfs that
	// the destructive commands would then delete.
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("cannot determine home directory to check rootfs_path: %w", err)
	}
	if err := ValidateRootfsPath(cfg.RootfsPath, root, home); err != nil {
		return nil, fmt.Errorf("invalid rootfs_path in config.toml: %w", err)
	}

	return cfg, nil
}
