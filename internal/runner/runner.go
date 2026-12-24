package runner

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// Runner executes system commands. Mockable for tests.
type Runner interface {
	// Run executes a command, returning combined output and error.
	Run(name string, args ...string) ([]byte, error)
	// RunAttached executes a command with stdin/stdout/stderr attached to the terminal.
	RunAttached(name string, args ...string) error
	// RunBackground starts a command detached from the terminal and returns immediately.
	// Stdin/stdout/stderr are connected to /dev/null.
	RunBackground(name string, args ...string) error
	// LookPath checks if a binary is in PATH.
	LookPath(name string) (string, error)
}

// ContextRunner also supports a bounded, non-interactive command.
type ContextRunner interface {
	Runner
	RunContext(ctx context.Context, name string, args ...string) ([]byte, error)
}

// SystemRunner executes real system commands.
type SystemRunner struct{}

func (r *SystemRunner) Run(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

func (r *SystemRunner) RunContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// A daemon descended from the command can outlive it with the output
	// pipe open. Do not wait indefinitely for that pipe after exit.
	cmd.WaitDelay = time.Second
	return cmd.CombinedOutput()
}

func (r *SystemRunner) RunAttached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (r *SystemRunner) RunBackground(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	return cmd.Start()
}

func (r *SystemRunner) LookPath(name string) (string, error) {
	return exec.LookPath(name)
}
