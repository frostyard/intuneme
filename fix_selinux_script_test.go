package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// scripts/fix-selinux.sh repairs SELinux in place for existing installs. It
// runs as root on the host, so it must do that repair and nothing else: an
// older version also installed a broad polkit rule. Stub tools log each call.
func TestFixSELinuxScriptChangesOnlySELinux(t *testing.T) {
	tmp := t.TempDir()
	bin, rootfs, log := filepath.Join(tmp, "bin"), filepath.Join(tmp, "rootfs"), filepath.Join(tmp, "log")
	for _, dir := range []string{bin, rootfs} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\necho \"${0##*/} $*\" >>'" + log + "'\n"
	for _, tool := range []string{"sudo", "checkmodule", "semodule_package"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(stub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "scripts/fix-selinux.sh", "--rootfs", rootfs)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+tmp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	// The module files are in a random temporary directory.
	calls := regexp.MustCompile(`\S+/intuneme-machined`).ReplaceAllString(string(data), "intuneme-machined")
	got := strings.Split(strings.TrimSpace(calls), "\n")
	want := []string{
		"sudo semanage fcontext -a -t container_file_t " + rootfs + "(/.*)?",
		"sudo restorecon -RF " + rootfs,
		"checkmodule -M -m -o intuneme-machined.mod intuneme-machined.te",
		"semodule_package -o intuneme-machined.pp -m intuneme-machined.mod",
		"sudo semodule -X 300 -i intuneme-machined.pp",
	}
	if !slices.Equal(got, want) {
		t.Errorf("script calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
