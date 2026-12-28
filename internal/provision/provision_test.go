package provision

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/frostyard/intuneme/internal/nspawn"
	"github.com/frostyard/std/reporter"
)

type mockRunner struct {
	commands []string
	outputs  [][]byte // if non-empty, popped in order for Run calls
	writes   map[string]string
}

func (m *mockRunner) Run(name string, args ...string) ([]byte, error) {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	if name == "sudo" && len(args) >= 4 && args[0] == "install" {
		src, dst := args[len(args)-2], args[len(args)-1]
		if data, err := os.ReadFile(src); err == nil {
			if m.writes == nil {
				m.writes = map[string]string{}
			}
			m.writes[dst] = string(data)
		}
	}
	if len(m.outputs) > 0 {
		out := m.outputs[0]
		m.outputs = m.outputs[1:]
		return out, nil
	}
	return nil, nil
}

func (m *mockRunner) RunAttached(name string, args ...string) error {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	return nil
}

func (m *mockRunner) RunBackground(name string, args ...string) error {
	m.commands = append(m.commands, name+" "+strings.Join(args, " "))
	return nil
}

func (m *mockRunner) LookPath(name string) (string, error) {
	return "/usr/bin/" + name, nil
}

func TestWriteFixups(t *testing.T) {
	r := &mockRunner{}
	rootfs := "/tmp/test-rootfs"

	err := WriteFixups(r, rootfs, "testuser", 1000, 1000, "testhost")
	if err != nil {
		t.Fatalf("WriteFixups error: %v", err)
	}

	// Verify sudo commands were issued for key files
	allCmds := strings.Join(r.commands, "\n")

	for _, want := range []string{
		"etc/hostname",
		"etc/hosts",
		"fix-home-ownership.service",
		"intuneme.sh",
		"sudoers.d/intuneme",
	} {
		if !strings.Contains(allCmds, want) {
			t.Errorf("expected command referencing %q, not found in:\n%s", want, allCmds)
		}
	}

	// Verify symlinks were created
	for _, want := range []string{
		"fix-home-ownership.service",
	} {
		found := false
		for _, cmd := range r.commands {
			if strings.Contains(cmd, "ln -sf") && strings.Contains(cmd, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected symlink command for %q", want)
		}
	}
}

func TestContainerSudoersRuleIsScoped(t *testing.T) {
	rule := containerSudoersRule("testuser")
	if strings.Contains(rule, "NOPASSWD: ALL") || strings.Contains(rule, "NOPASSWD:ALL") {
		t.Fatalf("container sudoers rule must not grant unrestricted root: %q", rule)
	}
	if strings.Contains(rule, "*") {
		t.Errorf("rule must not contain wildcards: %q", rule)
	}
	want := "# Installed by intuneme for testuser: no passwordless sudo grants.\n"
	if rule != want {
		t.Errorf("rule = %q, want %q", rule, want)
	}
}

func TestEnsureContainerSudoers(t *testing.T) {
	r := &mockRunner{}
	rootfs := t.TempDir()
	if err := EnsureContainerSudoers(r, rootfs, "testuser"); err != nil {
		t.Fatalf("EnsureContainerSudoers error: %v", err)
	}
	got, ok := r.writes[filepath.Join(rootfs, "etc", "sudoers.d", "intuneme")]
	if !ok {
		t.Fatalf("sudoers file was not written; commands: %v", r.commands)
	}
	if got != containerSudoersRule("testuser") {
		t.Errorf("sudoers content = %q, want %q", got, containerSudoersRule("testuser"))
	}
	if strings.Contains(got, "NOPASSWD: ALL") || strings.Contains(got, "NOPASSWD:ALL") {
		t.Errorf("container sudoers must not grant unrestricted root: %q", got)
	}
}

func TestWriteFixupsWritesScopedSudoers(t *testing.T) {
	r := &mockRunner{}
	rootfs := t.TempDir()
	if err := WriteFixups(r, rootfs, "testuser", 1000, 1000, "testhost"); err != nil {
		t.Fatalf("WriteFixups error: %v", err)
	}
	got, ok := r.writes[filepath.Join(rootfs, "etc", "sudoers.d", "intuneme")]
	if !ok {
		t.Fatalf("sudoers file was not written; commands: %v", r.commands)
	}
	if strings.Contains(got, "NOPASSWD: ALL") || strings.Contains(got, "NOPASSWD:ALL") {
		t.Fatalf("unrestricted container sudo rule written: %q", got)
	}
	if strings.Contains(got, "NOPASSWD") {
		t.Errorf("unexpected passwordless grant: %q", got)
	}
}

func TestInstallSessionScripts(t *testing.T) {
	r := &mockRunner{}
	if err := InstallSessionScripts(r, "/tmp/test-rootfs"); err != nil {
		t.Fatalf("InstallSessionScripts error: %v", err)
	}
	allCmds := strings.Join(r.commands, "\n")

	// Both the shared script (in usr/local/bin) and the profile.d entry point
	// must be written.
	for _, want := range []string{
		"usr/local/bin/intuneme-session-setup",
		"etc/profile.d/intuneme.sh",
		"etc/opt/edge/policies/managed/intuneme-command-line-flags.json",
	} {
		if !strings.Contains(allCmds, want) {
			t.Errorf("expected command referencing %q, not found in:\n%s", want, allCmds)
		}
	}

	foundInstall := false
	for _, command := range r.commands {
		if strings.Contains(command, "install -m 0644") && strings.Contains(command, "etc/opt/edge/policies/managed/intuneme-command-line-flags.json") {
			foundInstall = true
			break
		}
	}
	if !foundInstall {
		t.Errorf("expected install -m 0644 command for Edge policy, not found in:\n%s", allCmds)
	}
}

// TestSessionSetupScriptContent guards the two fixes that make the broker work
// on the non-login launch path: pushing env into the D-Bus activation
// environment, and unlocking the keyring with a real empty password.
func TestSessionSetupScriptContent(t *testing.T) {
	script := string(intuneSessionSetupScript)
	for _, want := range []string{
		"dbus-update-activation-environment", // broker inherits DISPLAY/XAUTHORITY
		"import-environment",
		`echo "" | gnome-keyring-daemon --unlock`, // empty pw via newline, not EOF
		"pkill -u",                        // reliable single-daemon unlock
		"export XDG_SESSION_TYPE=wayland", // WebRTC screen capture through the portal
	} {
		if !strings.Contains(script, want) {
			t.Errorf("session-setup script missing required snippet %q", want)
		}
	}
	// The broken restart of the (D-Bus-activated, not a unit) user broker must
	// not be reintroduced.
	if strings.Contains(script, "restart microsoft-identity-broker.service") {
		t.Error("session-setup must not restart the user identity broker (it is D-Bus-activated, not a systemd unit)")
	}
}

func TestSetContainerPassword(t *testing.T) {
	r := &mockRunner{}
	err := SetContainerPassword(r, "/rootfs", "alice", "H@rdPa$$w0rd!")
	if err != nil {
		t.Fatalf("SetContainerPassword error: %v", err)
	}
	if len(r.commands) != 1 {
		t.Fatalf("expected 1 command, got %d: %v", len(r.commands), r.commands)
	}
	cmd := r.commands[0]

	// The password must NOT appear in the command string (no shell interpolation).
	if strings.Contains(cmd, "H@rdPa$$w0rd!") {
		t.Errorf("password must not appear in command args, got: %s", cmd)
	}
	// Must use bind-ro to pass the file into the container.
	if !strings.Contains(cmd, "--bind-ro=") {
		t.Errorf("expected --bind-ro= in command, got: %s", cmd)
	}
	// Must redirect the file into chpasswd inside the container.
	if !strings.Contains(cmd, "chpasswd < /run/chpasswd-input") {
		t.Errorf("expected 'chpasswd < /run/chpasswd-input' in command, got: %s", cmd)
	}
}

func TestSetContainerPasswordSpecialChars(t *testing.T) {
	// A password with a single-quote would break the old shell interpolation approach.
	r := &mockRunner{}
	err := SetContainerPassword(r, "/rootfs", "alice", "It'sAGr8Pass!")
	if err != nil {
		t.Fatalf("SetContainerPassword error: %v", err)
	}
	if strings.Contains(r.commands[0], "It'sAGr8Pass!") {
		t.Errorf("password must not appear literally in command, got: %s", r.commands[0])
	}
}

func TestFindGroupGID(t *testing.T) {
	cases := []struct {
		name    string
		content string
		group   string
		want    int
	}{
		{
			name:    "found",
			content: "root:x:0:\nvideo:x:44:\nrender:x:991:\n",
			group:   "render",
			want:    991,
		},
		{
			name:    "not found",
			content: "root:x:0:\nvideo:x:44:\n",
			group:   "render",
			want:    -1,
		},
		{
			name:    "empty file",
			content: "",
			group:   "render",
			want:    -1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "group")
			if err := os.WriteFile(tmp, []byte(tc.content), 0644); err != nil {
				t.Fatalf("write temp group file: %v", err)
			}
			got, err := findGroupGID(tmp, tc.group)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("findGroupGID(%q) = %d, want %d", tc.group, got, tc.want)
			}
		})
	}

	// Malformed GID should return an error
	t.Run("malformed GID", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "group")
		if err := os.WriteFile(tmp, []byte("render:x:notanumber:\n"), 0644); err != nil {
			t.Fatalf("write temp group file: %v", err)
		}
		_, err := findGroupGID(tmp, "render")
		if err == nil {
			t.Error("expected error for malformed GID, got nil")
		}
	})
}

func TestFindGroupByGID(t *testing.T) {
	cases := []struct {
		name    string
		content string
		gid     int
		want    string
	}{
		{
			name:    "found",
			content: "root:x:0:\nvideo:x:44:\nrender:x:991:\n",
			gid:     991,
			want:    "render",
		},
		{
			name:    "not found",
			content: "root:x:0:\nvideo:x:44:\n",
			gid:     991,
			want:    "",
		},
		{
			name:    "finds correct group among many",
			content: "root:x:0:\nsystemd-resolve:x:992:\nrender:x:991:\n",
			gid:     992,
			want:    "systemd-resolve",
		},
		{
			name:    "empty file",
			content: "",
			gid:     100,
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "group")
			if err := os.WriteFile(tmp, []byte(tc.content), 0644); err != nil {
				t.Fatalf("write temp group file: %v", err)
			}
			got, err := findGroupByGID(tmp, tc.gid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("findGroupByGID(%d) = %q, want %q", tc.gid, got, tc.want)
			}
		})
	}
}

func TestFindFreeSystemGID(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    int
	}{
		{
			name:    "sparse file picks 999",
			content: "root:x:0:\nvideo:x:44:\nrender:x:991:\n",
			want:    999,
		},
		{
			name:    "999 taken picks 998",
			content: "root:x:0:\nfoo:x:999:\n",
			want:    998,
		},
		{
			name:    "empty file picks 999",
			content: "",
			want:    999,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "group")
			if err := os.WriteFile(tmp, []byte(tc.content), 0644); err != nil {
				t.Fatalf("write temp group file: %v", err)
			}
			got, err := findFreeSystemGID(tmp)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("findFreeSystemGID() = %d, want %d", got, tc.want)
			}
		})
	}

	// Full range should return error
	t.Run("no free GID", func(t *testing.T) {
		var lines []string
		for i := 100; i <= 999; i++ {
			lines = append(lines, fmt.Sprintf("g%d:x:%d:", i, i))
		}
		tmp := filepath.Join(t.TempDir(), "group")
		if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
			t.Fatalf("write temp group file: %v", err)
		}
		_, err := findFreeSystemGID(tmp)
		if err == nil {
			t.Error("expected error when no free GID available, got nil")
		}
	})
}

func TestEnsureRenderGroup(t *testing.T) {
	t.Run("group missing creates it", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nvideo:x:44:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 991)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 1 {
			t.Fatalf("expected 1 command, got %d: %v", len(r.commands), r.commands)
		}
		cmd := r.commands[0]
		if !strings.Contains(cmd, "groupadd") || !strings.Contains(cmd, "991") {
			t.Errorf("expected groupadd with GID 991, got: %s", cmd)
		}
	})

	t.Run("group exists with correct GID is noop", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nrender:x:991:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 991)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 0 {
			t.Errorf("expected no commands for matching GID, got: %v", r.commands)
		}
	})

	t.Run("group exists with wrong GID modifies it", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nrender:x:500:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 991)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 1 {
			t.Fatalf("expected 1 command, got %d: %v", len(r.commands), r.commands)
		}
		cmd := r.commands[0]
		if !strings.Contains(cmd, "groupmod") || !strings.Contains(cmd, "991") {
			t.Errorf("expected groupmod with GID 991, got: %s", cmd)
		}
	})

	t.Run("GID conflict reassigns conflicting group first", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		// render exists at GID 500, but target GID 992 is taken by systemd-resolve
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nrender:x:500:\nsystemd-resolve:x:992:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 992)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 2 {
			t.Fatalf("expected 2 commands, got %d: %v", len(r.commands), r.commands)
		}
		// First command: reassign systemd-resolve to a free GID
		if !strings.Contains(r.commands[0], "groupmod") || !strings.Contains(r.commands[0], "systemd-resolve") {
			t.Errorf("expected first command to reassign systemd-resolve, got: %s", r.commands[0])
		}
		// Second command: set render to target GID
		if !strings.Contains(r.commands[1], "groupmod") || !strings.Contains(r.commands[1], "992") || !strings.Contains(r.commands[1], "render") {
			t.Errorf("expected second command to set render GID to 992, got: %s", r.commands[1])
		}
	})

	t.Run("no conflict when render group is missing and GID is free", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		// render doesn't exist, target GID 992 is free
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nvideo:x:44:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 992)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 1 {
			t.Fatalf("expected 1 command (groupadd only), got %d: %v", len(r.commands), r.commands)
		}
		if !strings.Contains(r.commands[0], "groupadd") {
			t.Errorf("expected groupadd, got: %s", r.commands[0])
		}
	})

	t.Run("GID conflict when render group is missing", func(t *testing.T) {
		tmp := t.TempDir()
		groupFile := filepath.Join(tmp, "etc", "group")
		if err := os.MkdirAll(filepath.Dir(groupFile), 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		// render doesn't exist, but target GID 992 is taken by systemd-resolve
		if err := os.WriteFile(groupFile, []byte("root:x:0:\nsystemd-resolve:x:992:\n"), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}

		r := &mockRunner{}
		err := EnsureRenderGroup(r, reporter.NoopReporter{}, tmp, 992)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(r.commands) != 2 {
			t.Fatalf("expected 2 commands, got %d: %v", len(r.commands), r.commands)
		}
		// First: reassign conflicting group
		if !strings.Contains(r.commands[0], "groupmod") || !strings.Contains(r.commands[0], "systemd-resolve") {
			t.Errorf("expected first command to reassign systemd-resolve, got: %s", r.commands[0])
		}
		// Second: groupadd render
		if !strings.Contains(r.commands[1], "groupadd") || !strings.Contains(r.commands[1], "render") {
			t.Errorf("expected second command to groupadd render, got: %s", r.commands[1])
		}
	})
}

func TestCreateContainerUserIncludesRender(t *testing.T) {
	tmp := t.TempDir()
	etcDir := filepath.Join(tmp, "etc")
	if err := os.MkdirAll(etcDir, 0755); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "passwd"), []byte("root:x:0:0:root:/root:/bin/bash\n"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "group"), []byte("root:x:0:\nrender:x:991:\n"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}

	r := &mockRunner{}
	err := CreateContainerUser(r, reporter.NoopReporter{}, tmp, "alice", 1000, 1000)
	if err != nil {
		t.Fatalf("CreateContainerUser error: %v", err)
	}

	allCmds := strings.Join(r.commands, "\n")
	if !strings.Contains(allCmds, "render") {
		t.Errorf("expected 'render' in group list, commands:\n%s", allCmds)
	}
}

func TestCreateContainerUserNoRenderGroupSkipsIt(t *testing.T) {
	tmp := t.TempDir()
	etcDir := filepath.Join(tmp, "etc")
	if err := os.MkdirAll(etcDir, 0755); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "passwd"), []byte("root:x:0:0:root:/root:/bin/bash\n"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(etcDir, "group"), []byte("root:x:0:\nvideo:x:44:\n"), 0644); err != nil {
		t.Fatalf("setup: %v", err)
	}

	r := &mockRunner{}
	err := CreateContainerUser(r, reporter.NoopReporter{}, tmp, "alice", 1000, 1000)
	if err != nil {
		t.Fatalf("CreateContainerUser error: %v", err)
	}

	allCmds := strings.Join(r.commands, "\n")
	if strings.Contains(allCmds, "render") {
		t.Errorf("expected no 'render' when group absent, commands:\n%s", allCmds)
	}
}

func FuzzFindGroupGID(f *testing.F) {
	f.Add("root:x:0:\nvideo:x:44:\nrender:x:991:\n", "render")
	f.Add("root:x:0:\n", "render")
	f.Add("", "render")
	f.Add("render:x:notanumber:\n", "render")
	f.Add(":::\n", "root")
	f.Add("a:b:1:c:d:e:f\n", "a")

	f.Fuzz(func(t *testing.T, content, group string) {
		tmp := filepath.Join(t.TempDir(), "group")
		if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
			t.Fatalf("write temp file: %v", err)
		}
		gid, err := findGroupGID(tmp, group)
		if err != nil {
			return // parse errors are expected for malformed input
		}
		if gid < -1 {
			t.Errorf("findGroupGID returned unexpected GID %d", gid)
		}
	})
}

func FuzzFindUserByUID(f *testing.F) {
	f.Add("root:x:0:0:root:/root:/bin/bash\n", 0)
	f.Add("nobody:x:65534:65534::/nonexistent:/usr/sbin/nologin\n", 1000)
	f.Add("", 0)
	f.Add(":::\n", 0)
	f.Add("user:x:abc:1000::/home/user:/bin/bash\n", 1000)

	f.Fuzz(func(t *testing.T, content string, uid int) {
		tmp := filepath.Join(t.TempDir(), "passwd")
		if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
			t.Fatalf("write temp file: %v", err)
		}
		// Must never panic.
		_, err := findUserByUID(tmp, uid)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func FuzzFindFreeSystemGID(f *testing.F) {
	f.Add("root:x:0:\nvideo:x:44:\nrender:x:991:\n")
	f.Add("")
	f.Add("foo:x:999:\n")
	f.Add(":::\n")
	f.Add("a:b:notanumber:\n")

	f.Fuzz(func(t *testing.T, content string) {
		tmp := filepath.Join(t.TempDir(), "group")
		if err := os.WriteFile(tmp, []byte(content), 0644); err != nil {
			t.Fatalf("write temp file: %v", err)
		}
		// Must never panic.
		gid, err := findFreeSystemGID(tmp)
		if err != nil {
			return // expected when all GIDs are taken
		}
		if gid < 100 || gid > 999 {
			t.Errorf("findFreeSystemGID returned GID %d outside range 100-999", gid)
		}
	})
}

func TestRequiredRuntimeGroups_IncludesPlugdev(t *testing.T) {
	groups := requiredRuntimeGroups()
	found := false
	for _, g := range groups {
		if g == "plugdev" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("requiredRuntimeGroups() = %v, want it to include \"plugdev\"", groups)
	}
}

func TestEnsureUserGroups_SkipsWhenPresent(t *testing.T) {
	r := &mockRunner{
		outputs: [][]byte{
			[]byte("4242\n"),                       // machinectl show ... Leader (PID)
			[]byte("alice adm sudo video plugdev"), // id -nG alice
		},
	}

	added, err := EnsureUserGroups(r, "intuneme", "alice")
	if err != nil {
		t.Fatalf("EnsureUserGroups returned error: %v", err)
	}
	if len(added) != 0 {
		t.Errorf("added = %v, want empty slice", added)
	}
	for _, cmd := range r.commands {
		if strings.Contains(cmd, "usermod") {
			t.Errorf("usermod was invoked when not needed: %q", cmd)
		}
	}
}

func TestEnsureUserGroups_AddsWhenMissing(t *testing.T) {
	r := &mockRunner{
		outputs: [][]byte{
			[]byte("4242\n"),         // machinectl show ... Leader (PID)
			[]byte("alice adm sudo"), // id -nG alice (no plugdev)
		},
	}

	added, err := EnsureUserGroups(r, "intuneme", "alice")
	if err != nil {
		t.Fatalf("EnsureUserGroups returned error: %v", err)
	}
	if len(added) != 1 || added[0] != "plugdev" {
		t.Errorf("added = %v, want [plugdev]", added)
	}
	usermodCount := 0
	var usermodCmd string
	for _, cmd := range r.commands {
		if strings.Contains(cmd, "usermod") {
			usermodCount++
			usermodCmd = cmd
		}
	}
	if usermodCount != 1 {
		t.Errorf("usermod was invoked %d times, want exactly 1", usermodCount)
	}
	if !strings.Contains(usermodCmd, "usermod -aG plugdev alice") {
		t.Errorf("usermod cmd = %q, want it to include \"usermod -aG plugdev alice\"", usermodCmd)
	}
}

func TestPolkitRuleIsScoped(t *testing.T) {
	rule, err := polkitRule("intuneme", "testuser", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rule, `action.id === "org.freedesktop.machine1.shell"`) {
		t.Errorf("rule must allow interactive container shells: %s", rule)
	}
	for _, forbidden := range []string{
		"manage-machines",
		"manage-images",
		"machine1.login",
		"host-shell",
	} {
		if strings.Contains(rule, forbidden) {
			t.Errorf("rule must not grant %s: %s", forbidden, rule)
		}
	}
}

func TestWritePolkitRule(t *testing.T) {
	tmp := t.TempDir()
	rulesDir := filepath.Join(tmp, "etc", "polkit-1", "rules.d")

	r := &mockRunner{}
	err := InstallPolkitRule(r, rulesDir, "intuneme", "testuser", 1000)
	if err != nil {
		t.Fatalf("InstallPolkitRule error: %v", err)
	}

	// Basic check — at least some sudo commands were issued
	if len(r.commands) == 0 {
		t.Errorf("expected sudo commands for polkit installation")
	}
}

func TestBaseGroupsContainsPlugdev(t *testing.T) {
	if !strings.Contains(baseGroups, "plugdev") {
		t.Errorf("baseGroups = %q, must contain \"plugdev\" so the container user can talk to pcscd (issue #146)", baseGroups)
	}
}

// TestSessionSetupPropagatesWebKitWorkaround guards the identity broker's
// sign-in window. The broker is D-Bus activated, so exporting a variable in
// this script is not enough — it only reaches the broker if it is also named
// in the propagation list fed to dbus-update-activation-environment. Exporting
// without propagating looks correct and silently does nothing.
func TestSessionSetupPropagatesWebKitWorkaround(t *testing.T) {
	script := string(intuneSessionSetupScript)

	start := strings.Index(script, `_env_vars="`)
	if start < 0 {
		t.Fatal("session-setup script has no _env_vars assignment")
	}
	rest := script[start+len(`_env_vars="`):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		t.Fatal("unterminated _env_vars assignment")
	}
	propagated := rest[:end]

	for _, v := range []string{"WEBKIT_DISABLE_DMABUF_RENDERER", "WEBKIT_DISABLE_COMPOSITING_MODE"} {
		if !strings.Contains(script, "export "+v+"=1") {
			t.Errorf("session-setup must export %s", v)
		}
		if !strings.Contains(propagated, v) {
			t.Errorf("%s is exported but not in _env_vars, so the D-Bus-activated broker never sees it", v)
		}
	}
}

func TestOverrideX11Tmpfiles(t *testing.T) {
	r := &mockRunner{}
	if err := OverrideX11Tmpfiles(r, "/tmp/test-rootfs"); err != nil {
		t.Fatalf("OverrideX11Tmpfiles error: %v", err)
	}
	allCmds := strings.Join(r.commands, "\n")
	if !strings.Contains(allCmds, "etc/tmpfiles.d/x11.conf") {
		t.Errorf("expected the override to be written, commands were:\n%s", allCmds)
	}
}

// TestX11TmpfilesOverrideOmitsX11Unix guards the whole point of the file: it
// replaces the base image's x11.conf and must not name /tmp/.X11-unix. A
// directive on that path would re-create the rule that wipes the host's X11
// socket, because the container shares that directory with the host.
func TestX11TmpfilesOverrideOmitsX11Unix(t *testing.T) {
	for _, line := range directives(string(x11TmpfilesOverride)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[1] == "/tmp/.X11-unix" {
			t.Errorf("override must not carry a /tmp/.X11-unix directive, found: %q", line)
		}
	}
}

// TestX11TmpfilesOverrideKeepsVendorDirectives checks the override is a copy of
// the vendor file rather than a mask of it. Those paths are container-private,
// so dropping them would break X11 session and input-method clients inside the
// container for no gain.
func TestX11TmpfilesOverrideKeepsVendorDirectives(t *testing.T) {
	got := directives(string(x11TmpfilesOverride))
	for _, want := range []string{"/tmp/.ICE-unix", "/tmp/.XIM-unix", "/tmp/.font-unix", "/tmp/.X[0-9]*-lock"} {
		found := false
		for _, line := range got {
			if fields := strings.Fields(line); len(fields) > 1 && fields[1] == want {
				found = true
			}
		}
		if !found {
			t.Errorf("override drops the vendor directive for %s", want)
		}
	}
}

// directives returns the active (non-blank, non-comment) lines of a
// tmpfiles.d fragment.
func directives(conf string) []string {
	var out []string
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

func TestSessionRestartDoesNotNeedPrivilegeElevation(t *testing.T) {
	script := string(intuneSessionSetupScript)
	if strings.Contains(script, "sudo systemctl") {
		t.Fatal("session requires setuid elevation")
	}
	if !strings.Contains(script, "systemctl --no-ask-password restart microsoft-identity-device-broker.service") {
		t.Fatal("missing constrained D-Bus restart")
	}
	r := &mockRunner{}
	if err := InstallSessionScripts(r, "/fixture"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r.commands, "\n"), "/fixture/etc/polkit-1/rules.d/49-intuneme-broker.rules") {
		t.Fatal("upgrade did not install restart policy")
	}
}

// nspawn takes PATH from the host systemd default unless the command sets it,
// and that default has no /usr/sbin on NixOS, so every provisioning exec needs it.
func TestProvisioningNspawnCommandsSetPATH(t *testing.T) {
	want := "--setenv=PATH=" + nspawn.StandardPATH

	assertPATH := func(t *testing.T, r *mockRunner) {
		t.Helper()
		seen := 0
		for _, cmd := range r.commands {
			if !strings.HasPrefix(cmd, "sudo systemd-nspawn ") {
				continue
			}
			seen++
			if !strings.Contains(cmd, want) {
				t.Errorf("nspawn command without %s: %s", want, cmd)
			}
		}
		if seen == 0 {
			t.Fatalf("expected at least one nspawn command, got: %v", r.commands)
		}
	}

	rootfs := func(t *testing.T, passwd, group string) string {
		t.Helper()
		tmp := t.TempDir()
		etc := filepath.Join(tmp, "etc")
		if err := os.MkdirAll(etc, 0755); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(etc, "passwd"), []byte(passwd), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(filepath.Join(etc, "group"), []byte(group), 0644); err != nil {
			t.Fatalf("setup: %v", err)
		}
		return tmp
	}

	const rootOnly = "root:x:0:0:root:/root:/bin/bash\n"
	const rootPasswd = "root:x:0:0:root:/root:/bin/bash\nubuntu:x:1000:1000::/home/ubuntu:/bin/bash\n"
	const rootGroup = "root:x:0:\nvideo:x:44:\n"

	t.Run("useradd", func(t *testing.T) {
		r := &mockRunner{}
		if err := CreateContainerUser(r, reporter.NoopReporter{}, rootfs(t, rootOnly, rootGroup), "alice", 1000, 1000); err != nil {
			t.Fatalf("CreateContainerUser: %v", err)
		}
		assertPATH(t, r)
	})

	t.Run("usermod rename", func(t *testing.T) {
		r := &mockRunner{}
		if err := CreateContainerUser(r, reporter.NoopReporter{}, rootfs(t, rootPasswd, rootGroup), "alice", 1000, 1000); err != nil {
			t.Fatalf("CreateContainerUser: %v", err)
		}
		assertPATH(t, r)
	})

	t.Run("usermod groups", func(t *testing.T) {
		r := &mockRunner{}
		const alicePasswd = "root:x:0:0:root:/root:/bin/bash\nalice:x:1000:1000::/home/alice:/bin/bash\n"
		if err := CreateContainerUser(r, reporter.NoopReporter{}, rootfs(t, alicePasswd, rootGroup), "alice", 1000, 1000); err != nil {
			t.Fatalf("CreateContainerUser: %v", err)
		}
		assertPATH(t, r)
	})

	t.Run("groupadd render", func(t *testing.T) {
		r := &mockRunner{}
		if err := EnsureRenderGroup(r, reporter.NoopReporter{}, rootfs(t, rootOnly, rootGroup), 991); err != nil {
			t.Fatalf("EnsureRenderGroup: %v", err)
		}
		assertPATH(t, r)
	})

	t.Run("groupmod render and conflicting group", func(t *testing.T) {
		r := &mockRunner{}
		const conflictGroup = "root:x:0:\nrender:x:990:\nsystemd-resolve:x:991:\n"
		if err := EnsureRenderGroup(r, reporter.NoopReporter{}, rootfs(t, rootOnly, conflictGroup), 991); err != nil {
			t.Fatalf("EnsureRenderGroup: %v", err)
		}
		if len(r.commands) < 2 {
			t.Fatalf("expected reassign and groupmod, got: %v", r.commands)
		}
		assertPATH(t, r)
	})

	t.Run("chpasswd", func(t *testing.T) {
		r := &mockRunner{}
		if err := SetContainerPassword(r, rootfs(t, rootOnly, rootGroup), "alice", "Passw0rd!Passw0rd"); err != nil {
			t.Fatalf("SetContainerPassword: %v", err)
		}
		assertPATH(t, r)
	})
}
