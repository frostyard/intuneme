package provision

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHostShellAuthorizationDecisions(t *testing.T) {
	rule, err := polkitRule("intuneme", "alice", 1000)
	if err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node required for polkit decision tests")
	}
	harness := `let rule; const polkit={Result:{YES:"yes"},addRule:r=>rule=r};
` + rule + `
for (const [id,machine,user,uid,want] of [
 ["shell","intuneme","alice",1000,"yes"],
 ["shell","intuneme","root",1000,undefined],
 ["shell","intuneme","0",1000,undefined],
 ["shell","intuneme","1000",1000,undefined],
 ["shell","intuneme","bob",1000,undefined],
 ["shell","other","alice",1000,undefined],
 ["shell",".host","alice",1000,undefined],
 ["shell","intuneme","alice",1001,undefined],
 ["host-shell",".host","alice",1000,undefined],
 ["manage-machines","intuneme","alice",1000,undefined],
 ["shell",undefined,undefined,1000,undefined]
]) {
 const got=rule({id:"org.freedesktop.machine1."+id,lookup:k=>({machine,user})[k]}, {uid,isInGroup:()=>true});
 if(got!==want)throw new Error(JSON.stringify({id,machine,user,uid,got,want}));
}
`
	if out, err := exec.Command(node, "-e", harness).CombinedOutput(); err != nil {
		t.Fatalf("policy: %v: %s", err, out)
	}
	for _, user := range []string{"root", "0", "00", "1000"} {
		if _, err := polkitRule("intuneme", user, 1000); err == nil {
			t.Fatal("accepted root identity")
		}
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
