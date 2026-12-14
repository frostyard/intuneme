package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The release workflows run only on tag pushes and after Tests on main, so
// these tests are their pull-request gate.

type workflowStep struct {
	ID              string            `yaml:"id"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	If              string            `yaml:"if"`
	With            map[string]string `yaml:"with"`
	ContinueOnError yaml.Node         `yaml:"continue-on-error"`
}

type workflowEnvironment struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

type workflowJob struct {
	If              string              `yaml:"if"`
	Needs           yaml.Node           `yaml:"needs"`
	Permissions     map[string]string   `yaml:"permissions"`
	Environment     workflowEnvironment `yaml:"environment"`
	ContinueOnError yaml.Node           `yaml:"continue-on-error"`
	// Concurrency is decoded only so a contract test can prove a job leaves
	// concurrency to the workflow-level group. Any non-zero node is refused,
	// in shorthand (`concurrency: pages`) and mapping form alike.
	Concurrency yaml.Node      `yaml:"concurrency"`
	Steps       []workflowStep `yaml:"steps"`
}

// workflowPush holds the known push filters; Extra collects any other filter
// (for example branches-ignore or paths-ignore) so a contract test can refuse
// it instead of silently ignoring it.
type workflowPush struct {
	Tags     []string             `yaml:"tags"`
	Branches []string             `yaml:"branches"`
	Paths    []string             `yaml:"paths"`
	Extra    map[string]yaml.Node `yaml:",inline"`
}

// workflowOn holds the known triggers; Extra collects any other trigger so a
// contract test can refuse it instead of silently ignoring it.
type workflowOn struct {
	Push             workflowPush         `yaml:"push"`
	WorkflowDispatch yaml.Node            `yaml:"workflow_dispatch"`
	Extra            map[string]yaml.Node `yaml:",inline"`
}

type workflowFile struct {
	On          workflowOn             `yaml:"on"`
	Permissions map[string]string      `yaml:"permissions"`
	Jobs        map[string]workflowJob `yaml:"jobs"`
	Concurrency struct {
		Group            string    `yaml:"group"`
		CancelInProgress yaml.Node `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

// shaPinned matches an action reference pinned to a full commit SHA
// (frostyard/core ADR-0021).
var shaPinned = regexp.MustCompile(`@[0-9a-f]{40}$`)

func readWorkflow(t *testing.T, path string) workflowFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var wf workflowFile
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return wf
}

func releaseJob(t *testing.T) workflowJob {
	t.Helper()
	wf := readWorkflow(t, ".github/workflows/release.yml")
	if len(wf.On.Push.Tags) == 0 {
		t.Fatal("release workflow must run on tag pushes")
	}
	if len(wf.On.Push.Branches) != 0 {
		t.Fatalf("release workflow branch filters = %v, want a tag-only push trigger", wf.On.Push.Branches)
	}
	job, ok := wf.Jobs["goreleaser"]
	if !ok {
		t.Fatal("release workflow is missing the goreleaser job")
	}
	return job
}

// stepIndex returns the index of the first step whose action starts with
// prefix, or -1.
func stepIndex(job workflowJob, prefix string) int {
	for i, step := range job.Steps {
		if strings.HasPrefix(step.Uses, prefix) {
			return i
		}
	}
	return -1
}

// TestReleaseWorkflowRequestsAptPublicationForTags pins the publication
// contract of frostyard/core ADR-0055 and ADR-0056: a tag release asks
// frostyard/apt-publisher to publish its .deb with one unguarded `publish-deb`
// repository_dispatch that may not continue on error (if it fails, nothing
// was published). The publisher, not this workflow, dispatches `build` to
// frostyard/snosi once the package is installable, so a direct snosi dispatch
// or a repogen publish step here is refused.
func TestReleaseWorkflowRequestsAptPublicationForTags(t *testing.T) {
	job := releaseJob(t)
	if job.If != "" {
		t.Fatalf("goreleaser job has guard %q; tag releases must reach the publication request", job.If)
	}

	request := -1
	for i, step := range job.Steps {
		if strings.HasPrefix(step.Uses, "frostyard/repogen/") {
			t.Fatalf("release workflow uses %s; the .deb is published by frostyard/apt-publisher", step.Uses)
		}
		if !strings.HasPrefix(step.Uses, "peter-evans/repository-dispatch@") {
			continue
		}
		switch step.With["repository"] {
		case "frostyard/snosi":
			t.Fatal("release workflow dispatches to frostyard/snosi; frostyard/apt-publisher does after publishing")
		case "frostyard/apt-publisher":
			if request >= 0 {
				t.Fatal("release workflow has more than one request to frostyard/apt-publisher, want 1")
			}
			request = i
			if !shaPinned.MatchString(step.Uses) {
				t.Errorf("publication request uses %q, want it pinned to a full commit SHA", step.Uses)
			}
			if got := step.With["event-type"]; got != "publish-deb" {
				t.Errorf("publication request event-type = %q, want publish-deb", got)
			}
			if got := step.With["token"]; got != "${{ secrets.APT_PUBLISH_TOKEN }}" {
				t.Errorf("publication request token = %q, want ${{ secrets.APT_PUBLISH_TOKEN }}", got)
			}
			if step.If != "" {
				t.Errorf("publication request has guard %q; tag releases must reach it", step.If)
			}
			if !step.ContinueOnError.IsZero() {
				t.Error("publication request sets continue-on-error; a failed request must fail the release")
			}
			payload := step.With["client-payload"]
			for _, want := range []string{`"repo": "${{ github.repository }}"`, `"tag": "${{ github.ref_name }}"`} {
				if !strings.Contains(payload, want) {
					t.Errorf("publication request client-payload %q lacks %s", payload, want)
				}
			}
		}
	}
	if request < 0 {
		t.Fatal("release workflow must send a publish-deb request to frostyard/apt-publisher")
	}

	// apt-publisher downloads the release assets and verifies their
	// attestations as soon as it runs, so both must exist before the request.
	for _, prior := range []string{"goreleaser/goreleaser-action@", "actions/attest-build-provenance@"} {
		if i := stepIndex(job, prior); i < 0 || i > request {
			t.Errorf("%s step must run before the publication request", strings.TrimSuffix(prior, "@"))
		}
	}
}

// TestReleaseWorkflowAttestsDebProvenance pins what apt-publisher's
// registration of intuneme (`attested=yes`) depends on: it refuses any .deb
// without build provenance from this repository's workflow at
// refs/tags/<tag>. The goreleaser job therefore grants id-token and
// attestations write, and runs SHA-pinned actions/attest-build-provenance
// over dist/*.deb.
func TestReleaseWorkflowAttestsDebProvenance(t *testing.T) {
	job := releaseJob(t)
	for _, scope := range []string{"id-token", "attestations"} {
		if got := job.Permissions[scope]; got != "write" {
			t.Errorf("goreleaser job permissions.%s = %q, want write (actions/attest-build-provenance needs it)", scope, got)
		}
	}

	i := stepIndex(job, "actions/attest-build-provenance@")
	if i < 0 {
		t.Fatal("release workflow must run actions/attest-build-provenance over the release assets")
	}
	step := job.Steps[i]
	if !shaPinned.MatchString(step.Uses) {
		t.Errorf("attest step uses %q, want it pinned to a full commit SHA", step.Uses)
	}
	if step.If != "" {
		t.Errorf("attest step has guard %q; every tag release must attest", step.If)
	}
	subjects := strings.Fields(step.With["subject-path"])
	if !slices.Contains(subjects, "dist/*.deb") {
		t.Errorf("attest step subject-path = %v, want it to include dist/*.deb", subjects)
	}
}

// TestSnapshotWorkflowDoesNotPublishPackages keeps the rolling `dev`
// prerelease out of the APT repository. Its .deb is versioned from the next
// major (`incmajor`, for example 1.0.0.dev), which would sort above every real
// release, and its provenance names refs/heads/main rather than a tag.
func TestSnapshotWorkflowDoesNotPublishPackages(t *testing.T) {
	wf := readWorkflow(t, ".github/workflows/snapshot.yml")
	if len(wf.Jobs) == 0 {
		t.Fatal("snapshot workflow has no jobs")
	}
	for name, job := range wf.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "frostyard/repogen/") {
				t.Errorf("snapshot job %s uses %s; snapshots must not publish packages", name, step.Uses)
			}
			if strings.HasPrefix(step.Uses, "peter-evans/repository-dispatch@") &&
				step.With["repository"] == "frostyard/apt-publisher" {
				t.Errorf("snapshot job %s requests APT publication; only tag releases may", name)
			}
		}
	}
}

// workflowGoVersion checks that go.mod is the only Go version source.
// Walk mappings rather than text so quoted keys and flow mappings count too.
func workflowGoVersion(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	var walk func(*yaml.Node) error
	walk = func(node *yaml.Node) error {
		if node.Kind == yaml.MappingNode {
			var uses string
			var with *yaml.Node
			for i := 0; i < len(node.Content); i += 2 {
				key, value := node.Content[i], node.Content[i+1]
				switch key.Value {
				case "go-version":
					return fmt.Errorf("line %d: go-version is forbidden; use go-version-file: go.mod", key.Line)
				case "uses":
					uses = value.Value
				case "with":
					with = value
				}
			}
			if strings.HasPrefix(uses, "actions/setup-go@") {
				versionFile := ""
				if with != nil && with.Kind == yaml.MappingNode {
					for i := 0; i < len(with.Content); i += 2 {
						if with.Content[i].Value == "go-version-file" {
							versionFile = with.Content[i+1].Value
						}
					}
				}
				if versionFile != "go.mod" {
					return fmt.Errorf("line %d: setup-go requires go-version-file: go.mod", node.Line)
				}
			}
		}
		for _, child := range node.Content {
			if err := walk(child); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(&doc)
}

func TestGoVersionRule(t *testing.T) {
	for _, tc := range []struct {
		name, workflow string
		wantError      bool
	}{
		{"go.mod", "steps:\n  - uses: actions/setup-go@v7\n    with:\n      go-version-file: go.mod\n", false},
		{"stable", "steps:\n  - uses: actions/setup-go@v7\n    with:\n      go-version: stable\n", true},
		{"literal", "steps:\n  - uses: actions/setup-go@v7\n    with:\n      go-version: \"1.27.4\"\n", true},
		{"missing", "steps:\n  - uses: actions/setup-go@v7\n", true},
		{"other file", "steps:\n  - uses: actions/setup-go@v7\n    with:\n      go-version-file: other.mod\n", true},
		{"no setup-go", "steps:\n  - uses: actions/checkout@v7\n", false},
		{"elsewhere", "env:\n  go-version: stable\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := workflowGoVersion([]byte(tc.workflow)); (err != nil) != tc.wantError {
				t.Fatalf("workflowGoVersion() = %v, want error: %v", err, tc.wantError)
			}
		})
	}
}

func TestWorkflowGoVersionFromGoMod(t *testing.T) {
	entries, err := os.ReadDir(".github/workflows")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || (filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml") {
			continue
		}
		t.Run(entry.Name(), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(".github/workflows", entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := workflowGoVersion(data); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestSnapshotWorkflowRunsOneAtATime keeps parallel snapshot runs from racing
// on the assets of the rolling `dev` prerelease (422 already_exists, run
// 41258966652). A queued run must not cancel the run in progress, which can
// be midway through its uploads. Snapshots publish only after a push to
// main, so the job runs only after a successful Tests run that a push
// started: the branches filter matches the head branch, so a pull request
// run can match the trigger too. Only such a completion may join the shared
// group: GitHub cancels an older pending run when a newer one queues, and
// any other completion skips its job, so it must not replace a pending run
// that would publish. Both strings are compared whole, so a dropped clause or
// a weakened operator fails.
func TestSnapshotWorkflowRunsOneAtATime(t *testing.T) {
	wf := readWorkflow(t, ".github/workflows/snapshot.yml")
	const wantGroup = "${{ github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push' && 'snapshot-dev' || format('snapshot-skip-{0}', github.run_id) }}"
	if wf.Concurrency.Group != wantGroup {
		t.Errorf("snapshot concurrency group = %q, want %q", wf.Concurrency.Group, wantGroup)
	}
	const wantIf = "${{ github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push' }}"
	for name, job := range wf.Jobs {
		if job.If != wantIf {
			t.Errorf("snapshot job %s if = %q, want %q: publish snapshots only after a successful Tests run from a push to main", name, job.If, wantIf)
		}
	}
	if v := wf.Concurrency.CancelInProgress.Value; v != "false" {
		t.Errorf("snapshot cancel-in-progress = %q, want false", v)
	}
}
