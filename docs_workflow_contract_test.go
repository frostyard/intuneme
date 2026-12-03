package main

import (
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// needsJobs decodes a job's `needs:` value, which may be a single job name or
// a list.
func needsJobs(t *testing.T, node yaml.Node) []string {
	t.Helper()
	if node.IsZero() {
		return nil
	}
	var one string
	if err := node.Decode(&one); err == nil {
		return []string{one}
	}
	var many []string
	if err := node.Decode(&many); err != nil {
		t.Fatalf("decode needs: %v", err)
	}
	return many
}

// TestDocsWorkflowSeparatesPagesBuildFromDeploy pins the Deploy docs workflow to
// the two-job Pages layout. actions/deploy-pages looks the `github-pages`
// artifact up exactly once, as its first step and with no retry; when the
// upload ran in the same job as the deploy, that lookup could run a fraction of
// a second after the artifact was finalized and see an empty list
// (actions/deploy-pages#451). A separate build job delays the lookup until a
// new job has started, and confines the Pages and OIDC grants to the deploy job.
func TestDocsWorkflowSeparatesPagesBuildFromDeploy(t *testing.T) {
	wf := readWorkflow(t, ".github/workflows/docs.yml")

	if len(wf.Permissions) != 0 {
		t.Errorf("workflow permissions = %v, want none at the top level", wf.Permissions)
	}
	if len(wf.On.Push.Branches) != 1 || wf.On.Push.Branches[0] != "main" {
		t.Errorf("push branches = %v, want [main]", wf.On.Push.Branches)
	}
	for _, path := range []string{"site/**", "mkdocs.yml", "cmd/**", "internal/**", ".github/workflows/docs.yml"} {
		if !slices.Contains(wf.On.Push.Paths, path) {
			t.Errorf("push paths = %v, want %s", wf.On.Push.Paths, path)
		}
	}
	if wf.On.WorkflowDispatch.IsZero() {
		t.Error("workflow_dispatch is missing; authorized manual deploys must still work")
	}
	if wf.Concurrency.Group != "pages" {
		t.Errorf("concurrency group = %q, want pages", wf.Concurrency.Group)
	}
	if v := wf.Concurrency.CancelInProgress.Value; v != "true" {
		t.Errorf("cancel-in-progress = %q, want true", v)
	}

	build, ok := wf.Jobs["build"]
	if !ok {
		t.Fatal("docs workflow is missing the build job")
	}
	deploy, ok := wf.Jobs["deploy"]
	if !ok {
		t.Fatal("docs workflow is missing the deploy job")
	}
	if len(wf.Jobs) != 2 {
		t.Errorf("docs workflow has %d jobs, want exactly build and deploy", len(wf.Jobs))
	}

	// The build job may read the repository and nothing else.
	if len(build.Permissions) != 1 || build.Permissions["contents"] != "read" {
		t.Errorf("build job permissions = %v, want only contents: read", build.Permissions)
	}
	if needs := needsJobs(t, build.Needs); len(needs) != 0 {
		t.Errorf("build job needs %v; it must run first", needs)
	}
	if build.Environment.Name != "" {
		t.Errorf("build job sets environment %q; the Pages environment belongs to deploy", build.Environment.Name)
	}

	// The upload must be in the build job, with the pinned action and the
	// Pages artifact name and path unchanged.
	upload := -1
	for i, step := range build.Steps {
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			upload = i
		}
		if strings.HasPrefix(step.Uses, "actions/deploy-pages@") {
			t.Error("build job runs actions/deploy-pages; the deploy must be a separate job")
		}
	}
	if upload < 0 {
		t.Fatal("build job must upload the Pages artifact")
	}
	uploadStep := build.Steps[upload]
	if !shaPinned.MatchString(uploadStep.Uses) {
		t.Errorf("upload step uses %q, want a full commit SHA pin", uploadStep.Uses)
	}
	if got := uploadStep.With["name"]; got != "" && got != "github-pages" {
		t.Errorf("upload artifact name = %q, want the default github-pages", got)
	}
	if got := uploadStep.With["path"]; got != "_site" {
		t.Errorf("upload artifact path = %q, want _site", got)
	}
	for _, prior := range []string{"actions/checkout@", "actions/setup-go@", "actions/setup-python@"} {
		if i := stepIndex(build, prior); i < 0 || i > upload {
			t.Errorf("%s must run in the build job before the upload", strings.TrimSuffix(prior, "@"))
		}
	}
	if !hasRun(build, "make gendocs") || !hasRun(build, "mkdocs build") {
		t.Error("build job must run make gendocs and mkdocs build before the upload")
	}

	// The deploy job runs only after the build job succeeded, because `needs`
	// makes it wait for that job's completion.
	if needs := needsJobs(t, deploy.Needs); !slices.Contains(needs, "build") {
		t.Errorf("deploy job needs %v, want build", needs)
	}
	if len(deploy.Permissions) != 2 || deploy.Permissions["pages"] != "write" || deploy.Permissions["id-token"] != "write" {
		t.Errorf("deploy job permissions = %v, want only pages: write and id-token: write", deploy.Permissions)
	}
	if deploy.Environment.Name != "github-pages" {
		t.Errorf("deploy environment = %q, want github-pages", deploy.Environment.Name)
	}
	if !strings.Contains(deploy.Environment.URL, "steps.deployment.outputs.page_url") {
		t.Errorf("deploy environment url = %q, want the deployment step's page_url", deploy.Environment.URL)
	}
	if len(deploy.Steps) != 1 {
		t.Fatalf("deploy job has %d steps, want only actions/deploy-pages", len(deploy.Steps))
	}
	step := deploy.Steps[0]
	if !strings.HasPrefix(step.Uses, "actions/deploy-pages@") || !shaPinned.MatchString(step.Uses) {
		t.Errorf("deploy step uses %q, want a SHA-pinned actions/deploy-pages", step.Uses)
	}
	if step.With["artifact_name"] != "" {
		t.Errorf("deploy step artifact_name = %q; the default github-pages must match the upload", step.With["artifact_name"])
	}
	if step.ID != "deployment" {
		t.Errorf("deploy step id = %q, want deployment (the environment url reads it)", step.ID)
	}
}

func hasRun(job workflowJob, command string) bool {
	for _, step := range job.Steps {
		if step.Run == command {
			return true
		}
	}
	return false
}
