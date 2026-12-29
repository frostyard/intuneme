package nspawn

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run the actual Exec prologue, shared session setup, and Edge wrapper with
// fixture paths. A fake boot supplies the display marker; the activation
// command and Edge binary record what would reach the broker and browser.
func TestExecUsesCurrentBootDisplay(t *testing.T) {
	// Unix socket paths must fit in sockaddr_un, even under long test names.
	dir, err := os.MkdirTemp("", "intuneme-display-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	write := func(t *testing.T, name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	socket := func(t *testing.T, name string) {
		t.Helper()
		l, err := net.Listen("unix", filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	read := func(t *testing.T, path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	socket(t, "bus")
	socket(t, "X0")
	socket(t, "X1")
	socket(t, "X2")
	// Skip keyring init and stub every integration command the setup now calls.
	write(t, "keyring-ready", "", 0600)
	write(t, "systemctl", "#!/bin/sh\nexit 0\n", 0700)
	write(t, "dbus-update-activation-environment", `#!/bin/sh
for var do
    case "$var" in
        DISPLAY) printf 'DISPLAY=%s\n' "$DISPLAY" ;;
        WAYLAND_DISPLAY) printf 'WAYLAND_DISPLAY=%s\n' "$WAYLAND_DISPLAY" ;;
    esac
done > "$RESULT/broker"
`, 0700)
	write(t, "launch-edge", `#!/bin/sh
printf '%s\n' "$DISPLAY" "${WAYLAND_DISPLAY-<unset>}" "${XDG_SESSION_TYPE-<unset>}" > "$RESULT/app"
exec "$FIXTURE/microsoft-edge" edge-argument
`, 0700)
	write(t, "real-edge", `#!/bin/sh
printf '%s\n' "${DISPLAY-<unset>}" "$@" > "$RESULT/edge"
`, 0700)

	const keyringMarker = `"/tmp/.intuneme-keyring-init-done"`
	setup := read(t, "../provision/intuneme-session-setup.sh")
	if !strings.Contains(setup, keyringMarker) {
		t.Fatal("cannot stub the session setup keyring marker")
	}
	paths := strings.NewReplacer(
		"/etc/intuneme-host-display", `"$FIXTURE/boot-display"`,
		"/run/host-wayland", `"$FIXTURE/wayland"`,
		"/run/user/1000", `"$FIXTURE"`,
		"/usr/local/bin/intuneme-session-setup", `"$FIXTURE/session-setup"`,
		"/usr/bin/microsoft-edge", `"$FIXTURE/real-edge"`,
		keyringMarker, `"$FIXTURE/keyring-ready"`,
		StandardPATH, `"$FIXTURE:/usr/bin:/bin"`,
	)
	write(t, "session-setup", paths.Replace(setup), 0700)
	write(t, "microsoft-edge", paths.Replace(read(t, "../../ubuntu-intune/system_files/usr/local/bin/microsoft-edge")), 0700)

	boot := func(t *testing.T, display string) {
		t.Helper()
		r := &mockRunner{}
		got := hostDisplay(display, dir)
		if got != display {
			t.Fatalf("boot display = %q, want %q", got, display)
		}
		if err := WriteDisplayMarker(r, dir, got); err != nil {
			t.Fatal(err)
		}
		write(t, "boot-display", r.fileContent, 0600)
	}
	launch := func(t *testing.T, display string, wayland bool) {
		t.Helper()
		r := &mockRunner{}
		if err := Exec(r, 1000, "launch-edge"); err != nil {
			t.Fatal(err)
		}
		prefix := "sudo " + NsenterHelperPath + " exec "
		if len(r.commands) != 1 || !strings.HasPrefix(r.commands[0], prefix) {
			t.Fatalf("unexpected launch commands: %q", r.commands)
		}
		result := t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		// Keep the fixture shell alive until the background app finishes.
		cmd := exec.CommandContext(ctx, "bash", "-c", paths.Replace(strings.TrimPrefix(r.commands[0], prefix))+"\nwait")
		cmd.Env = []string{"FIXTURE=" + dir, "RESULT=" + result, "HOME=" + dir, "DISPLAY=:123"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("launch: %v\n%s", err, out)
		} else if len(out) != 0 {
			t.Errorf("unexpected launch output: %s", out)
		}
		wantApp := display + "\n<unset>\n<unset>\n"
		wantBroker := "DISPLAY=" + display + "\n"
		wantEdge := display + "\n--disable-gpu-sandbox\nedge-argument\n"
		if wayland {
			waylandPath := filepath.Join(dir, "wayland")
			wantApp = display + "\n" + waylandPath + "\nwayland\n"
			wantBroker += "WAYLAND_DISPLAY=" + waylandPath + "\n"
			wantEdge = "<unset>\n--enable-features=UseOzonePlatform\n--enable-features=WebRTCPipeWireCapturer\n--ozone-platform=wayland\n--disable-gpu-sandbox\nedge-argument\n"
		}
		for name, want := range map[string]string{"app": wantApp, "broker": wantBroker, "edge": wantEdge} {
			if got := read(t, filepath.Join(result, name)); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
	}

	t.Run("first boot X11", func(t *testing.T) {
		boot(t, ":1")
		launch(t, ":1", false)
	})
	t.Run("second boot X11", func(t *testing.T) {
		boot(t, ":2.0")
		// A placeholder from a missing mount must not count as a socket.
		write(t, "wayland", "", 0600)
		t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "wayland")) })
		launch(t, ":2.0", false)
	})
	t.Run("restart without DISPLAY", func(t *testing.T) {
		boot(t, "")
		launch(t, "", false)
	})
	t.Run("Wayland without X", func(t *testing.T) {
		boot(t, "")
		socket(t, "wayland")
		launch(t, "", true)
	})
	t.Run("missing boot marker", func(t *testing.T) {
		if err := os.Remove(filepath.Join(dir, "boot-display")); err != nil {
			t.Fatal(err)
		}
		launch(t, "", false)
	})
}
