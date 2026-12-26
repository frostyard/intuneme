package cmd

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/frostyard/intuneme/internal/runner"
	"golang.org/x/sys/unix"
)

func TestRecreatePublishesWithOneDirectoryExchange(t *testing.T) {
	root, active, r, _ := setupRecreateFS(t)
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	recreateMust(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	_, err = unix.InotifyAddWatch(fd, root, unix.IN_MOVED_FROM|unix.IN_MOVED_TO)
	recreateMust(t, err)
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))

	// Read the queued kernel events rather than polling for the absent name
	// (which can miss even a real gap). RENAME_EXCHANGE emits two reciprocal
	// moves; renaming via a temporary name leaves a third move in the trace,
	// exposing a point where interruption would leave no active rootfs.
	type move struct {
		name string
		mask uint32
	}
	var moves []move
	var cookies []uint32
	buf := make([]byte, 64*1024)
	n, err := unix.Read(fd, buf)
	recreateMust(t, err)
	for remaining := buf[:n]; len(remaining) != 0; {
		var event unix.InotifyEvent
		header, err := binary.Decode(remaining, binary.NativeEndian, &event)
		recreateMust(t, err)
		size := header + int(event.Len)
		if size > len(remaining) || event.Mask&unix.IN_Q_OVERFLOW != 0 {
			t.Fatalf("incomplete inotify trace: %+v", event)
		}
		if event.Mask&unix.IN_ISDIR != 0 {
			name := strings.TrimRight(string(remaining[header:size]), "\x00")
			moves = append(moves, move{name, event.Mask &^ unix.IN_ISDIR})
			cookies = append(cookies, event.Cookie)
		}
		remaining = remaining[size:]
	}
	// Allow either ordering of the two pairs, but no intermediate name.
	if len(moves) != 4 || cookies[0] == 0 || cookies[2] == 0 ||
		cookies[0] == cookies[2] || cookies[0] != cookies[1] || cookies[2] != cookies[3] {
		t.Fatalf("want exactly two paired directory moves for atomic exchange, got %v (cookies %v)", moves, cookies)
	}
	a, b := filepath.Base(active), filepath.Base(r.stage)
	if moves[0].name == b {
		a, b = b, a
	}
	want := [4]move{{a, unix.IN_MOVED_FROM}, {b, unix.IN_MOVED_TO}, {b, unix.IN_MOVED_FROM}, {a, unix.IN_MOVED_TO}}
	if [4]move(moves) != want {
		t.Fatalf("directory moves = %v, want reciprocal exchange %v", moves, want)
	}
}

// No real host commands: if start gets as far as sudo, it did not honor
// recreate's lock. Fail at authentication to stop there even under mutation.
type startLockProbe struct {
	runner.ContextRunner
}

func (*startLockProbe) RunAttached(string, ...string) error { return errRecreateInjected }

func TestStartRefusesWhileRecreateHoldsLock(t *testing.T) {
	root, _, r, _ := setupRecreateFS(t)
	var tried bool
	useRootfsExchange(t, func(real func(string, string) error, active, sibling string) error {
		tried = true
		if r.running {
			t.Fatal("start probe did not run during the stopped window")
		}
		if err := runStart(&startLockProbe{}, root); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("start during recreate should fail on the data directory lock, got %v", err)
		}
		return real(active, sibling)
	})
	recreateMust(t, recreateCmd.RunE(recreateCmd, nil))
	if !tried {
		t.Fatal("never tested start during the exchange")
	}
	if err := runStart(&startLockProbe{}, root); !errors.Is(err, errRecreateInjected) {
		t.Fatalf("after recreate releases the lock, start should reach sudo, got %v", err)
	}
	if _, err := os.Stat(r.stage); err != nil {
		t.Fatalf("blocked starts removed retained rootfs: %v", err)
	}
}
