package udev

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// hotplugRuns models the flat match clauses in these two rule files so the
// fixtures need neither real hardware nor a udev daemon. It deliberately
// rejects constructs it doesn't model; this is not a udev interpreter.
func hotplugRuns(t *testing.T, event map[string]string) []string {
	t.Helper()
	var runs []string
	for line := range strings.Lines(RulesContent() + "\n" + VideoRulesContent()) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		matched := true
		var run string
		for clause := range strings.SplitSeq(line, ", ") {
			key, value, isMatch := strings.Cut(clause, "==")
			if !isMatch {
				var ok bool
				key, value, ok = strings.Cut(clause, "+=")
				if !ok || key != "RUN" || run != "" {
					t.Fatalf("unsupported rule clause %q", clause)
				}
			}
			pattern, err := strconv.Unquote(value)
			if err != nil {
				t.Fatalf("invalid rule value in %q: %v", clause, err)
			}
			if isMatch {
				switch key {
				case "ACTION", "SUBSYSTEM", "KERNEL", "ATTR{idVendor}", "ATTRS{idVendor}",
					"ENV{ID_VENDOR_ID}", "ENV{DEVTYPE}", "ENV{PRODUCT}":
					// udev's trailing * also matches across slashes in PRODUCT.
					prefix, wildcard := strings.CutSuffix(pattern, "*")
					if strings.ContainsAny(prefix, "*?[]|") {
						t.Fatalf("unsupported match pattern %q", pattern)
					}
					match := event[key] == pattern
					if wildcard {
						match = strings.HasPrefix(event[key], prefix)
					}
					matched = matched && match
				default:
					t.Fatalf("unsupported match key %q", key)
				}
			} else {
				run = strings.NewReplacer("%k", event["KERNEL"],
					"%E{DEVNAME}", event["ENV{DEVNAME}"],
					"%E{BUSNUM}", event["ENV{BUSNUM}"],
					"%E{DEVNUM}", event["ENV{DEVNUM}"]).Replace(pattern)
			}
		}
		if matched && run != "" {
			runs = append(runs, run)
		}
	}
	return runs
}

func TestHotplugAddSelectsSupportedDevices(t *testing.T) {
	for _, tc := range []struct {
		name, subsystem, kernel, vendor, node string
	}{
		{"Yubico hidraw", "hidraw", "hidraw4", "1050", "/dev/hidraw4"},
		{"keyboard hidraw", "hidraw", "hidraw5", "046d", ""},
		{"hidraw with no USB parent", "hidraw", "hidraw6", "", ""},
		{"Yubico USB", "usb", "1-1", "1050", "/dev/bus/usb/001/004"},
		{"USB disk", "usb", "1-2", "0781", ""},
		{"camera", "video4linux", "video0", "", "/dev/video0"},
		{"media controller", "media", "media0", "", "/dev/media0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := map[string]string{"ACTION": "add", "SUBSYSTEM": tc.subsystem, "KERNEL": tc.kernel}
			switch tc.subsystem {
			case "hidraw":
				event["ATTRS{idVendor}"] = tc.vendor
			case "usb":
				event["ATTR{idVendor}"] = tc.vendor
				event["ENV{DEVNAME}"] = "/dev/bus/usb/001/004"
			}
			var want []string
			if tc.node != "" {
				want = []string{ScriptPath() + " add " + tc.node}
			}
			if got := hotplugRuns(t, event); !slices.Equal(got, want) {
				t.Errorf("scheduled commands = %q, want %q", got, want)
			}
		})
	}
}

func TestHotplugHidrawRemove(t *testing.T) {
	// A systemd 257 hidraw remove event supplies neither a parent vendor
	// attribute nor ID_VENDOR_ID. Forwarded-device state is available even
	// when the device was found by start rather than a udev add event.
	runs := hotplugRuns(t, map[string]string{
		"ACTION": "remove", "SUBSYSTEM": "hidraw", "KERNEL": "hidraw4",
	})
	want := []string{ScriptPath() + " remove /dev/hidraw4"}
	if !slices.Equal(runs, want) {
		t.Fatalf("scheduled commands = %q, want %q", runs, want)
	}
	for _, tracked := range []bool{true, false} {
		name := "untracked"
		if tracked {
			name = "tracked"
		}
		t.Run(name, func(t *testing.T) {
			testHidrawRemoval(t, strings.Fields(runs[0])[1:], tracked)
		})
	}
}

func testHidrawRemoval(t *testing.T, args []string, tracked bool) {
	t.Helper()
	root := t.TempDir()
	state, node, bin := filepath.Join(root, "state"), filepath.Join(root, "container/hidraw4"), filepath.Join(root, "bin")
	for _, dir := range []string{state, filepath.Dir(node), bin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stateFile := filepath.Join(state, "_dev_hidraw4")
	if tracked {
		if err := os.WriteFile(stateFile, []byte("/dev/hidraw4\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"machinectl": "[ \"$*\" = 'show testmachine -p Leader --value' ] && echo 1234",
		"logger":     ":",
		"nsenter": `[ "$*" = '-t 1234 -m -- rm -f /dev/hidraw4' ] || exit 1
	exec rm -f -- "$FIXTURE_NODE"`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"rm", "tr"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	const stateAssignment = `STATE_DIR="/run/intuneme/devices"`
	script := ScriptContent("testmachine")
	if strings.Count(script, stateAssignment) != 1 {
		t.Fatal("cannot redirect hotplug state into the fixture")
	}
	script = strings.Replace(script, stateAssignment, `STATE_DIR="$FIXTURE_STATE"`, 1)
	cmd := exec.CommandContext(t.Context(), "/bin/bash", append([]string{"-c", script, "usb-hotplug"}, args...)...)
	cmd.Env = []string{"PATH=" + bin, "FIXTURE_NODE=" + node, "FIXTURE_STATE=" + state}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hotplug helper: %v: %s", err, out)
	}
	if _, err := os.Stat(node); (tracked && !errors.Is(err, os.ErrNotExist)) || (!tracked && err != nil) {
		t.Errorf("container node after remove (tracked=%v): stat err = %v", tracked, err)
	}
	if _, err := os.Stat(stateFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state remains after remove: stat err = %v", err)
	}
}
