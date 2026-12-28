package provision

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHostShellAuthorizationDecisions(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node required for polkit decision tests")
	}
	const machine = "intuneme"
	check := func(t *testing.T, rule, user string) {
		t.Helper()
		// The first case models polkit before 127: the caller has a name
		// and no uid property. Refusals must leave the decision to polkit.
		harness := `let rule; const polkit={Result:{YES:"yes"},addRule:r=>rule=r};
` + rule + `
const [machine, user] = process.argv.slice(1);
for (const [id, targetMachine, targetUser, subject, want] of [
 ["shell", machine, user, {user}, "yes"],
 ["shell", machine, user, {user, uid:1000}, "yes"],
 ["shell", machine, user, {user:"bob", uid:1000}, undefined],
 ["shell", machine, user, {uid:1000}, undefined],
 ["shell", machine, user, {user:"1000"}, undefined],
 ["shell", machine, user, {user:user.toUpperCase()}, undefined],
 ["shell", machine, "root", {user}, undefined],
 ["shell", machine, "0", {user}, undefined],
 ["shell", machine, "1000", {user}, undefined],
 ["shell", machine, "bob", {user}, undefined],
 ["shell", "other", user, {user}, undefined],
 ["shell", ".host", user, {user}, undefined],
 ["host-shell", ".host", user, {user}, undefined],
 ["login", machine, user, {user}, undefined],
 ["manage-machines", machine, user, {user}, undefined],
 ["manage-images", machine, user, {user}, undefined],
 ["shell", undefined, user, {user}, undefined],
 ["shell", machine, undefined, {user}, undefined]
]) {
 const action = {id:"org.freedesktop.machine1." + id, lookup:k=>({machine:targetMachine, user:targetUser})[k]};
 const got = rule(action, {...subject, isInGroup:()=>true});
 if (got !== want) throw new Error(JSON.stringify({id, targetMachine, targetUser, subject, got, want}));
}
`
		if out, err := exec.Command(node, "-e", harness, machine, user).CombinedOutput(); err != nil {
			t.Fatalf("policy: %v: %s", err, out)
		}
	}
	for _, user := range []string{"alice", `EXAMPLE\al"ice@USER@@MACHINE@`} {
		t.Run(user, func(t *testing.T) {
			rule, err := polkitRule(machine, user, 1000)
			if err != nil {
				t.Fatal(err)
			}
			check(t, rule, user)
		})
	}
	t.Run("reference", func(t *testing.T) {
		rule, err := os.ReadFile("../../polkit/50-intuneme.rules")
		if err != nil {
			t.Fatal(err)
		}
		check(t, string(rule), "example-user")
	})
}

func TestHostShellRejectsInvalidIdentity(t *testing.T) {
	for _, user := range []string{"", "root", "0", "00", "1000", "-1000", "al\x00ice", "al\xffice"} {
		t.Run(user, func(t *testing.T) {
			r := &mockRunner{}
			if err := InstallPolkitRule(r, t.TempDir(), "intuneme", user, 1000); err == nil {
				t.Fatalf("accepted invalid host user %q", user)
			}
			if len(r.commands) != 0 {
				t.Fatalf("ran commands for invalid user %q: %v", user, r.commands)
			}
		})
	}
}

// noSudoRunner runs a "sudo" command as the test user, so a test can check the
// real result of `sudo install` in a temporary directory.
type noSudoRunner struct{ mockRunner }

func (r *noSudoRunner) RunAttached(name string, args ...string) error {
	if name != "sudo" {
		return fmt.Errorf("unexpected command %s %v", name, args)
	}
	return exec.Command(args[0], args[1:]...).Run()
}

// A rule file that an older intuneme or another tool wrote must not survive:
// start calls InstallPolkitRule to revoke broad grants (ADR-0002).
func TestInstallPolkitRuleReplacesExistingRule(t *testing.T) {
	rulesDir := t.TempDir()
	dest := filepath.Join(rulesDir, "50-intuneme.rules")
	broad := `polkit.addRule(function(action, subject) { if (subject.isInGroup("wheel")) { return polkit.Result.YES; } });`
	if err := os.WriteFile(dest, []byte(broad), 0600); err != nil {
		t.Fatal(err)
	}
	if err := InstallPolkitRule(&noSudoRunner{}, rulesDir, "intuneme", "alice", 1000); err != nil {
		t.Fatal(err)
	}
	want, err := polkitRule("intuneme", "alice", 1000)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("rule file = %q, want only the generated rule %q", got, want)
	}
	fi, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0644 {
		t.Errorf("rule file mode = %o, want 644", fi.Mode().Perm())
	}
}
