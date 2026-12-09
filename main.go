package main

import (
	"io"
	"os"

	"github.com/frostyard/clix"
	"github.com/frostyard/intuneme/cmd"
	"github.com/frostyard/intuneme/internal/nshelper"
	"github.com/frostyard/intuneme/internal/problemrec"
	pkgversion "github.com/frostyard/intuneme/internal/version"
	"github.com/frostyard/std/problems"
	"github.com/spf13/cobra"
)

var version = "dev"
var commit = "none"
var date = "unknown"
var builtBy = "local"

// problemOpts are the options of the problem recorder. Only tests set them
// (problems.WithSocket).
var problemOpts []problems.Option

// doctorCommandPath is the command path of the read-only doctor. Cobra builds
// it from the root's Use and the subcommand's Use.
const doctorCommandPath = "intuneme doctor"

// probeArg is a flag no command knows: the registration pass fails on it
// before Cobra runs anything or sets a flag value.
const probeArg = "--__clix_flags_probe__"

// resolveDoctor reports whether Cobra resolves os.Args to the doctor command.
// Doctor must not start the problem recorder, which creates a crash file even
// when the run succeeds, so the answer is needed before the recorder starts.
//
// The resolution has to use the same tree and flag set as execution, and clix
// registers its common flags (--json, --verbose, --dry-run, --silent) inside
// App.Run. So this pass asks App.Run to register them with an argument that is
// not a command and not a known flag: it fails before any command runs and
// before any flag value is set, and its output is discarded. The flags stay
// registered on the root; the commands fang adds for the pass are removed so
// the real run starts from exactly the tree it would have without the pass,
// then Cobra's own Find resolves the real arguments.
func resolveDoctor(app clix.App) bool {
	root := cmd.RootCmd()
	before := make(map[*cobra.Command]struct{}, len(root.Commands()))
	for _, c := range root.Commands() {
		before[c] = struct{}{}
	}
	// Cobra merges the root's persistent flags into the local set of every
	// command it visits, and clix's own registration refuses a subcommand that
	// defines one of its reserved flags. So the subcommands' own flags are
	// saved before the pass and put back after it: the real run then registers
	// exactly as it would without this one.
	saved := saveSubcommandFlags(root)
	stdout, stderr := root.OutOrStdout(), root.ErrOrStderr()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{probeArg})
	_ = app.Run(root)
	root.SetArgs(nil)
	root.SetOut(stdout)
	root.SetErr(stderr)
	var added []*cobra.Command
	for _, c := range root.Commands() {
		if _, ok := before[c]; !ok {
			added = append(added, c)
		}
	}
	root.RemoveCommand(added...)

	found, _, err := root.Find(os.Args[1:])
	restoreSubcommandFlags(saved)
	if err != nil {
		return false
	}
	return found.CommandPath() == doctorCommandPath
}

// subcommandFlags is one subcommand with a scratch command that holds copies
// of its own flags before the registration pass.
type subcommandFlags struct {
	cmd   *cobra.Command
	saved *cobra.Command
}

// saveSubcommandFlags records the flags of every subcommand, so the
// registration and resolution passes can leave no trace.
func saveSubcommandFlags(root *cobra.Command) []subcommandFlags {
	var saved []subcommandFlags
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		copy := &cobra.Command{Use: c.Name()}
		copy.Flags().AddFlagSet(c.Flags())
		copy.PersistentFlags().AddFlagSet(c.PersistentFlags())
		saved = append(saved, subcommandFlags{cmd: c, saved: copy})
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	for _, child := range root.Commands() {
		walk(child)
	}
	return saved
}

// restoreSubcommandFlags puts back the flags the resolution passes merged or
// added, with cobra's ResetFlags and the saved pointers.
func restoreSubcommandFlags(saved []subcommandFlags) {
	for _, entry := range saved {
		entry.cmd.ResetFlags()
		entry.cmd.Flags().AddFlagSet(entry.saved.Flags())
		entry.cmd.PersistentFlags().AddFlagSet(entry.saved.PersistentFlags())
	}
}

func main() {
	// The intuneme binary is also installed as the privileged helper. Dispatch
	// on argv[0] before Cobra sees the helper's arguments.
	if nshelper.IsMachineHelperName(os.Args[0]) {
		os.Exit(nshelper.MachineMain(os.Args[1:]))
	}
	if nshelper.IsHelperName(os.Args[0]) {
		os.Exit(nshelper.Main(os.Args[1:]))
	}

	pkgversion.Version = version

	app := clix.App{
		Version: version,
		Commit:  commit,
		Date:    date,
		BuiltBy: builtBy,
	}

	// Problem records go to the local journal only, and only from a release
	// build. They start after the helper dispatch above: the root helpers
	// never record. RecoverPanic must be deferred directly; it panics again,
	// so a panic still exits 2. A CrashOutput error changes nothing. Doctor is
	// read-only from process startup and starts no recorder at all.
	if !resolveDoctor(app) {
		rec := problemrec.Init(version, problemOpts...)
		defer rec.RecoverPanic()
		_ = rec.CrashOutput()
	}

	if err := app.Run(cmd.RootCmd()); err != nil {
		os.Exit(1)
	}
}
