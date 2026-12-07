package cmd

import (
	"fmt"
	"strings"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/spf13/cobra"
)

var doctorOutput string

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check whether the host and container are ready (read-only)",
	Long: "Report each host readiness check with a fix, and change nothing.\n" +
		"The exit status is 1 exactly when a check failed. Warnings and skips\n" +
		"alone exit 0. Use --output json for a machine-readable report.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if doctorOutput != "text" && doctorOutput != "json" {
			return fmt.Errorf("invalid --output %q: use text or json", doctorOutput)
		}

		root, err := resolveRoot()
		if err != nil {
			return err
		}

		report := doctor.Run(doctor.Options{
			Root:   root,
			Runner: &runner.SystemRunner{},
			ProxyStatus: func(name string) (bool, string) {
				switch name {
				case doctor.ProxyBroker:
					status := brokerProxyStatus(root)
					return strings.HasPrefix(status, "running"), status
				case doctor.ProxyNotify:
					status := pidProxyStatus(root, "notify-proxy")
					return strings.HasPrefix(status, "running"), status
				case doctor.ProxyScreencast:
					status := pidProxyStatus(root, "screencast-proxy")
					return strings.HasPrefix(status, "running"), status
				default:
					return false, "unknown proxy"
				}
			},
		})

		if clix.JSONOutput || doctorOutput == "json" {
			// clix.OutputJSON is the one JSON writer the rest of the CLI uses.
			// The --output flag selects it even when the global --json flag was
			// not passed.
			previous := clix.JSONOutput
			clix.JSONOutput = true
			printed, err := clix.OutputJSON(report)
			clix.JSONOutput = previous
			if err != nil {
				return err
			}
			if !printed {
				return fmt.Errorf("doctor report did not reach the JSON writer")
			}
		} else {
			if rep == nil {
				rep = clix.NewReporter()
			}
			for _, line := range report.TextLines() {
				rep.Message("%s", line)
			}
		}

		if report.HasFailure() {
			return doctor.ErrChecksFailed
		}
		return nil
	},
}

func init() {
	doctorCmd.Flags().StringVar(&doctorOutput, "output", "text", "output format: text or json")
	rootCmd.AddCommand(doctorCmd)
}
