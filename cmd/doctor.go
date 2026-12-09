package cmd

import (
	"errors"
	"fmt"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/spf13/cobra"
)

// doctorOutput is the doctor's --output value.
var doctorOutput string

// errDoctorChecksFailed is the error of a report with a failed check. main
// turns any command error into exit 1, and only a failed check gets one here:
// warnings and skips alone exit 0.
var errDoctorChecksFailed = errors.New("a check failed")

// doctorRun builds the report. Only tests replace it, to pin the command's
// output shape and exit status for a fixed report.
var doctorRun = doctor.Run

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check whether the host is ready, and change nothing",
	Long: `Report each readiness check with a fix, and change nothing.

Exit 1 means a check failed; warnings and skips alone exit 0. --output json
prints the report as JSON. --root selects the intuneme data root.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if doctorOutput != "text" && doctorOutput != "json" {
			return fmt.Errorf("invalid --output %q: use text or json", doctorOutput)
		}
		root, err := resolveRoot()
		if err != nil {
			return err
		}

		report := doctorRun(doctor.Options{
			Root:        root,
			Runner:      &runner.SystemRunner{},
			ProxyStatus: doctorProxyStatus(root),
		})

		// --output json selects clix's JSON writer even when the global --json
		// flag was not passed. OutputJSON keeps its document on stdout; the
		// text form goes through the reporter.
		previous := clix.JSONOutput
		if doctorOutput == "json" {
			clix.JSONOutput = true
		}
		printed, err := clix.OutputJSON(report)
		clix.JSONOutput = previous
		if err != nil {
			return err
		}
		if !printed {
			r := rep
			if r == nil {
				r = clix.NewReporter()
			}
			for _, line := range report.TextLines() {
				r.Message("%s", line)
			}
		}

		for _, check := range report.Checks {
			if check.Status == doctor.Fail {
				return errDoctorChecksFailed
			}
		}
		return nil
	},
}

func init() {
	doctorCmd.Flags().StringVar(&doctorOutput, "output", "text", "output format: text or json")
	rootCmd.AddCommand(doctorCmd)
}
