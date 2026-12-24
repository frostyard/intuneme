package nspawn

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComplianceSetupDeadlineStopsSetup(t *testing.T) {
	if _, err := os.Stat("/usr/bin/timeout"); err != nil {
		t.Skip("GNU timeout is not available at the container path")
	}
	// Keep the AF_UNIX path short even when the test name is long.
	runtime, err := os.MkdirTemp("", "intuneme-timeout-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtime) })
	bus, err := net.Listen("unix", filepath.Join(runtime, "bus"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bus.Close() })
	setup := filepath.Join(runtime, "setup")
	started := filepath.Join(runtime, "started")
	if err := os.WriteFile(setup, []byte("#!/bin/bash\ntouch \"$XDG_RUNTIME_DIR/started\"\nexec /bin/sleep 5\n"), 0700); err != nil {
		t.Fatal(err)
	}

	script := strings.NewReplacer("/run/user/1234", runtime, "/usr/local/bin/intuneme-session-setup", setup).
		Replace(complianceSetupScript(1234, 500*time.Millisecond, 100*time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", script)
	cmd.WaitDelay = 250 * time.Millisecond
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 124 || ctx.Err() != nil {
		t.Fatalf("expected the container-side timeout to expire, got %v: %s", err, out)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("session setup never started before the timeout: %v", err)
	}
}
