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
// is not replaced: ValidateRootfsPath refuses it.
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
		if _, err := toml.Decode(string(data), cfg); err != nil {
			return nil, err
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
	if cfg.HimmelblauTerminalPasskey && !cfg.Himmelblau {
		return nil, fmt.Errorf("himmelblau_terminal_passkey requires himmelblau = true")
	}
	if cfg.HimmelblauTerminalPasskey && !gitCommitPattern.MatchString(cfg.HimmelblauTerminalPasskeySource) {
		return nil, fmt.Errorf("himmelblau_terminal_passkey requires a valid himmelblau_terminal_passkey_source commit")
	}
	if cfg.HimmelblauTerminalPasskeySource != "" && !cfg.HimmelblauTerminalPasskey {
		return nil, fmt.Errorf("himmelblau_terminal_passkey_source requires himmelblau_terminal_passkey = true")
	}

	return cfg, nil
}
