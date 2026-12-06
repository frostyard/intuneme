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
// string. The build_push job must additionally carry exactly one
// oras-project/setup-oras step before its Upload SBOM step: that step runs
// the `oras` CLI, so the install must come first, and the test rejects any
// setup-oras step after the upload in the same job. The check looks inside
// build_push rather than over the whole workflow because a workflow-wide
// presence check would pass with the install in another job, and an install
// in another job never supplies ORAS to build_push. The test checks this
// statically because Upload SBOM runs only on the default branch and on
// tags, so a normal pull request build never exercises the upload. The
// qualifying install must additionally run whenever Upload SBOM can run, and
// must not tolerate its own failure, or the upload reaches a missing oras
// CLI. To keep that guarantee checkable without a GitHub expression evaluator,
// the test pins Upload SBOM to one exact publication condition and requires
// the setup to match it or omit its `if`, which is GitHub's implicit
// success() — the same status semantics the pinned condition carries. This
// test is the pull-request gate of all these rules (#312, #314, #315).
func TestSetupOrasDownloadsWithoutToken(t *testing.T) {
	const (
		buildPushJob   = "build_push"
		uploadSBOMStep = "Upload SBOM"
		// The publication condition Upload SBOM must keep: non-PR, default
		// branch or tag. It holds no status function, so GitHub applies its
		// implicit success(): the upload never runs after an earlier failure.
		sbomPublicationCondition = `github.event_name != 'pull_request' && (github.ref == format('refs/heads/{0}', github.event.repository.default_branch) || startsWith(github.ref, 'refs/tags/'))`
	)
	data, err := os.ReadFile(".github/workflows/build-container.yml")
	if err != nil {
		t.Fatalf("read the image workflow: %v", err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name            string             `yaml:"name"`
				Uses            string             `yaml:"uses"`
				If              string             `yaml:"if"`
				ContinueOnError any                `yaml:"continue-on-error"`
				With            map[string]*string `yaml:"with"`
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
	// The qualifying setup: exactly one oras-project/setup-oras step before
	// Upload SBOM. A second install before the upload would make it ambiguous
	// which one must cover it, so the test refuses to guess.
	setupAt := -1
	for i, step := range job.Steps {
		if !isSetupOrasStep(step.Uses) {
			continue
		}
		if i > uploadAt {
			t.Fatalf("%s: oras-project/setup-oras (%q) runs after %q: Upload SBOM runs `oras`, and it runs only on main and on tags, so the install must come first", buildPushJob, step.Name, uploadSBOMStep)
		}
		if setupAt >= 0 {
			t.Fatalf("%s: two oras-project/setup-oras steps (%q and %q) run before %q: exactly one setup must qualify for it; update this test if the workflow intentionally installs ORAS twice", buildPushJob, job.Steps[setupAt].Name, step.Name, uploadSBOMStep)
		}
		setupAt = i
	}
	if setupAt < 0 {
		t.Fatalf("%s: no oras-project/setup-oras step: %q runs the oras CLI, so this job must install ORAS; an install in another job does not reach it", buildPushJob, uploadSBOMStep)
	}
	setup := job.Steps[setupAt]

	// Upload SBOM must keep the pinned publication condition, so the setup
	// guarantee below is checked against a fixed, status-implicit upload.
	// Any other condition moves the upload outside what this test can reason
	// about without evaluating GitHub expressions; an always() condition
	// would even let the upload run after a skipped or failed setup.
	upload := job.Steps[uploadAt]
	if upload.If != sbomPublicationCondition {
		t.Errorf("%s > %q: its condition `if: %s` must stay the pinned publication condition `if: %s`, which carries GitHub's implicit success(); update this test together with a deliberate condition change",
			buildPushJob, uploadSBOMStep, upload.If, sbomPublicationCondition)
	}

	// The setup must run whenever the pinned upload condition can run, or the
	// upload reaches the oras CLI with no install (#315). An equal condition
	// text is an equal coverage; an absent setup `if` is not unconditional, it
	// is GitHub's implicit success(), which is exactly what the pinned upload
	// condition carries, so it covers the upload. Any other setup condition
	// is rejected without evaluation, intentionally conservative, even when
	// semantically equal but written differently, so a narrower setup (for
	// example tags-only with default-branch uploads still enabled) cannot
	// slip through.
	if setup.If != "" && setup.If != sbomPublicationCondition {
		t.Errorf("%s > %q: its condition `if: %s` neither equals the condition of %q (`if: %s`) nor is absent (implicit success()): the ORAS setup must run whenever the upload can run, so repeat the upload's condition exactly or drop the setup's `if`",
			buildPushJob, setup.Name, setup.If, uploadSBOMStep, sbomPublicationCondition)
	}

	// A failed setup the workflow tolerates has the same effect as a missing
	// one: Upload SBOM would run `oras` with no install. Only an omitted or an
	// explicit false continue-on-error is safe; an expression or any other
	// nonliteral is rejected conservatively, because the test does not
	// evaluate it and it could resolve to true.
	switch v := setup.ContinueOnError.(type) {
	case nil:
	case bool:
		if v {
			t.Errorf("%s > %q: `continue-on-error: true` lets %q run after a failed ORAS install, when the oras CLI is missing; omit the key or set it to false", buildPushJob, setup.Name, uploadSBOMStep)
		}
	default:
		t.Errorf("%s > %q: `continue-on-error: %v` is not a literal false: only an omitted or an explicit false is safe on the ORAS setup, an expression could resolve to true and let %q run after a failed install", buildPushJob, setup.Name, v, uploadSBOMStep)
	}
}

// isSetupOrasStep reports whether 1 step's uses calls oras-project/setup-oras.
func isSetupOrasStep(uses string) bool {
	return strings.HasPrefix(uses, "oras-project/setup-oras@")
}
