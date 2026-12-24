package runner

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestRunContextBoundsInheritedOutputPipe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := &SystemRunner{}
	// The shell exits successfully while its child keeps both output streams
	// open. Only a bounded output wait can finish before the child exits.
	_, err := r.RunContext(ctx, "sh", "-c", "sleep 3 &")
	if !errors.Is(err, exec.ErrWaitDelay) || ctx.Err() != nil {
		t.Fatalf("expected the output wait limit, got %v (context: %v)", err, ctx.Err())
	}
}
