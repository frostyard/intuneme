package main

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The image signature check in internal/imagesig reads only the legacy cosign
// format: a manifest at tag sha256-<hex>.sig in the same repository, signed by
// ubuntu-intune/cosign.pub. The workflow that signs the image runs only on main
// and on tags, so this test is its pull-request gate: it fails when the signing
// step starts using another format, another key or a keyless flow.
func TestImageSigningContract(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/build-container.yml")
	if err != nil {
		t.Fatalf("read the image workflow: %v", err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("parse the image workflow: %v", err)
	}

	const howToFix = "internal/imagesig reads only the legacy .sig format signed by ubuntu-intune/cosign.pub, so the signing step and the verifier must change in the same pull request"

	imageSigns := 0
	for jobName, job := range workflow.Jobs {
		for _, step := range job.Steps {
			for _, command := range cosignSignCommands(step.Run) {
				if !strings.Contains(command, "--key env://COSIGN_PRIVATE_KEY") {
					t.Errorf("%s > %s: %q must sign with the repository key (--key env://COSIGN_PRIVATE_KEY); %s",
						jobName, step.Name, command, howToFix)
				}
				// A command that signs an image tag writes the legacy .sig
				// manifest the verifier reads. A command that signs a digest
				// (the SBOM artifact, which has no tag) is not read by the
				// verifier, so only the key is pinned there.
				if strings.Contains(command, "@") {
					continue
				}
				imageSigns++
				if !strings.Contains(command, "--new-bundle-format=false") {
					t.Errorf("%s > %s: %q must pass --new-bundle-format=false, or the signature lands in a format the verifier does not read; %s",
						jobName, step.Name, command, howToFix)
				}
			}
		}
	}
	if imageSigns == 0 {
		t.Fatalf("no `cosign sign` command signs an image tag: the image is unsigned, so init and recreate cannot check it. %s", howToFix)
	}
}

// cosignSignCommands returns the `cosign sign` commands of 1 run script, with
// its line continuations joined.
func cosignSignCommands(script string) []string {
	script = strings.ReplaceAll(script, "\\\n", " ")
	var commands []string
	for _, line := range strings.Split(script, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "cosign" || fields[1] != "sign" {
			continue
		}
		commands = append(commands, strings.TrimSpace(line))
	}
	return commands
}

// The ORAS release that oras-project/setup-oras downloads is public, and the
// action checks it against its own checksums. From v2.0.4 the action sends the
// job token (github.token) by default, and the job that installs ORAS has
// packages: write, so every setup-oras step must set token to the empty
// string. The install must also sit in the build_push job before its Upload
// SBOM step, which runs the oras CLI: a workflow-wide presence check alone
// would pass with the install in another job, and Upload SBOM runs only on
// main and on tags, so a pull request would not show it. This test is the
// pull-request gate of both rules (#312, #314).
func TestSetupOrasDownloadsWithoutToken(t *testing.T) {
	const (
		buildPushJob   = "build_push"
		uploadSBOMStep = "Upload SBOM"
	)
	data, err := os.ReadFile(".github/workflows/build-container.yml")
	if err != nil {
		t.Fatalf("read the image workflow: %v", err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string             `yaml:"name"`
				Uses string             `yaml:"uses"`
				With map[string]*string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatalf("parse the image workflow: %v", err)
	}

	setupOras := 0
	for jobName, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if !isSetupOrasStep(step.Uses) {
				continue
			}
			setupOras++
			token, ok := step.With["token"]
			if !ok || token == nil || *token != "" {
				t.Errorf("%s > %s: setup-oras must set `token: ''`, or it downloads ORAS with the job token, which has packages: write", jobName, step.Name)
			}
		}
	}
	if setupOras == 0 {
		t.Fatal("no step uses oras-project/setup-oras: the SBOM upload needs ORAS; update this test if the install moves")
	}

	job, ok := workflow.Jobs[buildPushJob]
	if !ok {
		t.Fatalf("%s: job not found in .github/workflows/build-container.yml: Upload SBOM runs there and needs the ORAS install; update this test if the job is renamed", buildPushJob)
	}
	uploadAt := -1
	for i, step := range job.Steps {
		if step.Name == uploadSBOMStep {
			uploadAt = i
			break
		}
	}
	if uploadAt < 0 {
		t.Fatalf("%s: no %q step: this test pins the ORAS install to run before it; update this test if the step is renamed", buildPushJob, uploadSBOMStep)
	}
	setupAt := -1
	for i, step := range job.Steps {
		if isSetupOrasStep(step.Uses) {
			setupAt = i
			break
		}
	}
	if setupAt < 0 {
		t.Fatalf("%s: no oras-project/setup-oras step: %q runs the oras CLI, so this job must install ORAS; an install in another job does not reach it", buildPushJob, uploadSBOMStep)
	}
	if setupAt > uploadAt {
		t.Fatalf("%s: oras-project/setup-oras (%q) runs after %q: Upload SBOM runs `oras`, and it runs only on main and on tags, so the install must come first", buildPushJob, job.Steps[setupAt].Name, uploadSBOMStep)
	}
}

// isSetupOrasStep reports whether 1 step's uses calls oras-project/setup-oras.
func isSetupOrasStep(uses string) bool {
	return strings.HasPrefix(uses, "oras-project/setup-oras@")
}
