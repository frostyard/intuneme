package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// docsConcurrencyGroup is the Deploy docs concurrency policy. Only a push run
// (which the workflow's push trigger restricts to main) enters the shared
// production group, so production runs still serialize; every manual run gets a
// group of its own from its run id. No ref text enters the group on purpose:
// GitHub compares concurrency group names case-insensitively and ignores case
// when comparing strings in expressions, so a group built from github.ref would
// fold a ref named Main onto refs/heads/main.
const docsConcurrencyGroup = "pages-${{ github.event_name == 'push' && 'production' || github.run_id }}"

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

// nodeIsTrue reports whether a YAML node decodes to the boolean true, so a
// `continue-on-error: true` (or any truthy spelling) is refused.
func nodeIsTrue(t *testing.T, node yaml.Node) bool {
	t.Helper()
	if node.IsZero() {
		return false
	}
	var b bool
	if err := node.Decode(&b); err != nil {
		t.Fatalf("decode boolean: %v", err)
	}
	return b
}

// nodeIsNull reports whether a YAML node is an explicit or implicit null, the
// only free-of-filters form of `workflow_dispatch:`.
func nodeIsNull(node yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null"
}

// checkoutActionPrefix matches an actions/checkout reference. GitHub resolves
// action references case-insensitively, so `Actions/Checkout@<sha>` names the
// same action as `actions/checkout@<sha>`; the credential rule below must see
// both spellings.
const checkoutActionPrefix = "actions/checkout@"

// checkoutStepIndex returns the index of the first checkout step, whatever its
// case, or -1.
func checkoutStepIndex(job workflowJob) int {
	for i, step := range job.Steps {
		if isCheckoutUse(step.Uses) {
			return i
		}
	}
	return -1
}

// isCheckoutUse reports whether a `uses:` reference names actions/checkout,
// ignoring case, as GitHub does.
func isCheckoutUse(uses string) bool {
	return strings.HasPrefix(strings.ToLower(uses), checkoutActionPrefix)
}

// checkoutCredentialProblems names every checkout step that does not drop the
// persisted credentials. The list is sorted so failure output is stable.
func checkoutCredentialProblems(wf workflowFile) []string {
	var problems []string
	for name, job := range wf.Jobs {
		for i, step := range job.Steps {
			if !isCheckoutUse(step.Uses) {
				continue
			}
			if got := step.With["persist-credentials"]; got != "false" {
				problems = append(problems, fmt.Sprintf("%s job step %d checkout persist-credentials = %q, want false", name, i, got))
			}
		}
	}
	slices.Sort(problems)
	return problems
}

// jobConcurrencyProblems names every job that sets a concurrency group of its
// own, in shorthand or mapping form. A job-level group is evaluated before the
// deploy job reaches the github-pages environment gate, so a run from another
// ref could cancel running work (cancel-in-progress true) or displace a pending
// job (GitHub keeps 1 pending job per group and cancels the previous one, even
// with cancel-in-progress false). The workflow-level group is the only safe
// isolation point, so the Pages jobs must leave concurrency unset.
func jobConcurrencyProblems(wf workflowFile) []string {
	var problems []string
	for name, job := range wf.Jobs {
		if !job.Concurrency.IsZero() {
			problems = append(problems, fmt.Sprintf("%s job sets its own concurrency; leave concurrency to the workflow-level group so another ref cannot cancel or displace production work", name))
		}
	}
	slices.Sort(problems)
	return problems
}

// runStepIndex returns the index of the first step whose `run` command is
// exactly command, or -1.
func runStepIndex(job workflowJob, command string) int {
	for i, step := range job.Steps {
		if step.Run == command {
			return i
		}
	}
	return -1
}

// TestDocsWorkflowSeparatesPagesBuildFromDeploy pins the Deploy docs workflow to
// the two-job Pages layout. actions/deploy-pages looks the `github-pages`
// artifact up exactly once, as its first step and with no retry; when the
// upload ran in the same job as the deploy, that lookup could run a fraction of
// a second after the artifact was finalized and see an empty list
// (actions/deploy-pages#451). A separate build job delays the lookup until a
// new job has started, and confines the Pages and OIDC grants to the deploy job.
//
// The test also pins the guards that keep that layout honest: only a push to
// main and unrestricted manual dispatch may run it, the deploy job must still
// depend on a successful build and keep default success semantics, the site
// build must happen before a single upload, and every checkout must drop the
// persisted credentials. The step checks cover the critical steps named below,
// not every step in the workflow.
func TestDocsWorkflowSeparatesPagesBuildFromDeploy(t *testing.T) {
	wf := readWorkflow(t, ".github/workflows/docs.yml")

	if len(wf.Permissions) != 0 {
		t.Errorf("workflow permissions = %v, want none at the top level", wf.Permissions)
	}

	// Triggers: push to main only, with the documented path set, plus an
	// unrestricted manual dispatch. Any other trigger or filter is refused so
	// this workflow cannot start a Pages deploy from an unexpected event.
	if len(wf.On.Extra) != 0 {
		t.Errorf("unexpected trigger(s) %v; the docs workflow may only run on push to main and manual dispatch", sortedKeys(wf.On.Extra))
	}
	if len(wf.On.Push.Tags) != 0 {
		t.Errorf("push tags = %v, want no tag filter", wf.On.Push.Tags)
	}
	if !slices.Equal(wf.On.Push.Branches, []string{"main"}) {
		t.Errorf("push branches = %v, want [main]", wf.On.Push.Branches)
	}
	wantPaths := []string{".github/workflows/docs.yml", "cmd/**", "internal/**", "mkdocs.yml", "site/**"}
	gotPaths := slices.Clone(wf.On.Push.Paths)
	slices.Sort(gotPaths)
	if !slices.Equal(gotPaths, wantPaths) {
		t.Errorf("push paths = %v, want exactly %v", wf.On.Push.Paths, wantPaths)
	}
	if len(wf.On.Push.Extra) != 0 {
		t.Errorf("unexpected push filter(s) %v; the docs workflow pins branches and paths only", sortedKeys(wf.On.Push.Extra))
	}
	if wf.On.WorkflowDispatch.IsZero() {
		t.Error("workflow_dispatch is missing; authorized manual deploys must still work")
	} else if !nodeIsNull(wf.On.WorkflowDispatch) {
		t.Errorf("workflow_dispatch is configured; unrestricted manual dispatch is required")
	}
	if wf.Concurrency.Group != docsConcurrencyGroup {
		t.Errorf("concurrency group = %q, want %q", wf.Concurrency.Group, docsConcurrencyGroup)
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

	// Neither job may carry a concurrency group: a job-level group is evaluated
	// before the deploy job reaches the github-pages environment gate, so
	// another ref's run could cancel running work or displace a pending job.
	for _, problem := range jobConcurrencyProblems(wf) {
		t.Error(problem)
	}

	// The build job may read the repository and nothing else.
	if len(build.Permissions) != 1 || build.Permissions["contents"] != "read" {
		t.Errorf("build job permissions = %v, want only contents: read", build.Permissions)
	}
	if needs := needsJobs(t, build.Needs); len(needs) != 0 {
		t.Errorf("build job needs %v; it must run first", needs)
	}
	if build.If != "" {
		t.Errorf("build job if = %q; build and deploy must run unconditionally", build.If)
	}
	if nodeIsTrue(t, build.ContinueOnError) {
		t.Error("build job has continue-on-error: true; a masked build failure would let the deploy run against a stale artifact")
	}
	if build.Environment.Name != "" {
		t.Errorf("build job sets environment %q; the Pages environment belongs to deploy", build.Environment.Name)
	}

	// The upload must be in the build job, exactly once, with the pinned action
	// and the Pages artifact name and path unchanged.
	upload := -1
	uploads := 0
	for i, step := range build.Steps {
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			upload = i
			uploads++
		}
		if strings.HasPrefix(step.Uses, "actions/deploy-pages@") {
			t.Error("build job runs actions/deploy-pages; the deploy must be a separate job")
		}
	}
	if uploads != 1 {
		t.Fatalf("build job has %d actions/upload-pages-artifact steps, want exactly 1", uploads)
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
	if uploadStep.If != "" || nodeIsTrue(t, uploadStep.ContinueOnError) {
		t.Error("upload step has an if or continue-on-error override; it must always run and must never fail silently")
	}

	// The site build must happen before the upload, and neither command may be
	// skipped or allowed to fail, or a stale or empty artifact would be
	// uploaded.
	for _, command := range []string{"make gendocs", "mkdocs build"} {
		idx := runStepIndex(build, command)
		if idx < 0 {
			t.Fatalf("build job does not run %q", command)
		}
		if idx > upload {
			t.Errorf("%q runs at step %d, after the upload at step %d", command, idx, upload)
		}
		step := build.Steps[idx]
		if step.If != "" || nodeIsTrue(t, step.ContinueOnError) {
			t.Errorf("%q is guarded by if or continue-on-error; the site build must always run and must never fail silently", command)
		}
	}
	// The generated CLI reference must exist before MkDocs renders the site,
	// or the uploaded site silently lacks it: make gendocs runs the build and
	// writes site/reference/cli/, and mkdocs build reads that tree. Both must
	// still precede the upload (checked above).
	gendocs := runStepIndex(build, "make gendocs")
	mkdocs := runStepIndex(build, "mkdocs build")
	if gendocs > mkdocs {
		t.Errorf("make gendocs runs at step %d, after mkdocs build at step %d; the generated CLI reference must exist before MkDocs renders the site", gendocs, mkdocs)
	}
	for _, prior := range []string{"actions/setup-go@", "actions/setup-python@"} {
		if i := stepIndex(build, prior); i < 0 || i > upload {
			t.Errorf("%s must run in the build job before the upload", strings.TrimSuffix(prior, "@"))
		}
	}
	if i := checkoutStepIndex(build); i < 0 || i > upload {
		t.Error("actions/checkout must run in the build job before the upload")
	}

	// The deploy job runs only after the build job succeeded, because `needs`
	// makes it wait for that job's completion; an if override on the job or the
	// deploy step (always(), failure(), cancelled()) would defeat that, and
	// continue-on-error would hide a failed deploy.
	if needs := needsJobs(t, deploy.Needs); !slices.Equal(needs, []string{"build"}) {
		t.Errorf("deploy job needs %v, want exactly [build]", needs)
	}
	if deploy.If != "" {
		t.Errorf("deploy job if = %q; needs already waits for a successful build, and an if override could run it after a failure", deploy.If)
	}
	if nodeIsTrue(t, deploy.ContinueOnError) {
		t.Error("deploy job has continue-on-error: true; a failed deploy must not appear successful")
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
	if step.If != "" || nodeIsTrue(t, step.ContinueOnError) {
		t.Error("deploy step has an if or continue-on-error override; it must always run and must never fail silently")
	}

	// Every checkout in the workflow must drop the persisted credentials, so
	// later steps in the read-only job cannot reuse the job's token. The step is
	// recognised whatever the case of its action reference.
	for _, problem := range checkoutCredentialProblems(wf) {
		t.Error(problem)
	}
}

// TestDocsWorkflowConcurrencyIsolatesManualRuns pins the case-safe concurrency
// policy. A workflow_dispatch run takes no part in the production group, so a
// manual run from any ref, main included, can neither cancel an active
// production run nor displace a pending one. The shared production group is
// safe only because the push trigger is main-only; the test refuses any ref
// text in the group, which is an explicit proof that a case-only difference
// such as refs/heads/Main cannot alias refs/heads/main through the group name.
func TestDocsWorkflowConcurrencyIsolatesManualRuns(t *testing.T) {
	wf := readWorkflow(t, ".github/workflows/docs.yml")
	group := wf.Concurrency.Group
	if group != docsConcurrencyGroup {
		t.Fatalf("concurrency group = %q, want %q", group, docsConcurrencyGroup)
	}

	// The production group may only hold push runs because every push run is a
	// main run. Any other push branch would let a non-main run share it.
	if !slices.Equal(wf.On.Push.Branches, []string{"main"}) {
		t.Errorf("push branches = %v; the shared production group relies on the push trigger being main-only", wf.On.Push.Branches)
	}

	// Explicit no-collision proof: the group reads no ref at all. A ref in the
	// group, or a main check by string comparison, would be case-insensitive on
	// GitHub's side and fold a ref named Main onto main.
	for _, ref := range []string{"github.ref", "github.head_ref", "ref_name"} {
		if strings.Contains(group, ref) {
			t.Errorf("concurrency group %q reads %q; a case-only ref difference could alias the production group", group, ref)
		}
	}

	// The production arm is a constant, so push runs share it and still
	// serialize; the manual arm is run-unique, so no run can displace another.
	if !strings.Contains(group, "github.event_name == 'push'") || !strings.Contains(group, "&& 'production' ||") {
		t.Errorf("concurrency group %q must key the shared production group on the push event only", group)
	}
	if !strings.Contains(group, "github.run_id") {
		t.Errorf("concurrency group %q must give every non-push run a group of its own", group)
	}
}

// TestDocsWorkflowRefusesJobLevelConcurrency pins that both Pages jobs leave
// concurrency to the workflow-level group. A job-level group is evaluated
// before the deploy job's github-pages environment gate, so a run from another
// ref could cancel an active production deployment (cancel-in-progress true) or
// displace a pending one (GitHub keeps 1 pending job per group and cancels the
// previous one, even with cancel-in-progress false). The guard accepts no form:
// a shorthand scalar and a mapping are both refused.
func TestDocsWorkflowRefusesJobLevelConcurrency(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "build shorthand",
			src:  "jobs:\n  build:\n    concurrency: pages\n",
			want: "build job sets its own concurrency",
		},
		{
			name: "deploy mapping",
			src:  "jobs:\n  deploy:\n    concurrency:\n      group: pages\n      cancel-in-progress: true\n",
			want: "deploy job sets its own concurrency",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wf workflowFile
			if err := yaml.Unmarshal([]byte(tc.src), &wf); err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			problems := jobConcurrencyProblems(wf)
			if len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("job concurrency check = %v, want 1 problem containing %q", problems, tc.want)
			}
		})
	}
}

// TestDocsWorkflowRefusesMixedCaseCheckoutWithoutCredentialCleanup pins the
// credential rule against a mixed-case action reference. GitHub resolves
// action references case-insensitively, so `Actions/Checkout@<sha>` runs the
// same checkout; a missing `persist-credentials: false` must fail the
// credential assertion itself, whatever the spelling. The fixture is parsed
// through the same decoder as the real workflow, and the positive control shows
// the fixture otherwise satisfies the rule.
func TestDocsWorkflowRefusesMixedCaseCheckoutWithoutCredentialCleanup(t *testing.T) {
	const sha = "3d3c42e5aac5ba805825da76410c181273ba90b1"
	for _, uses := range []string{"Actions/Checkout@" + sha, "ACTIONS/CHECKOUT@" + sha} {
		t.Run(uses, func(t *testing.T) {
			fixture := func(stepExtra string) workflowFile {
				src := "jobs:\n  build:\n    steps:\n      - uses: " + uses + "\n" + stepExtra
				var wf workflowFile
				if err := yaml.Unmarshal([]byte(src), &wf); err != nil {
					t.Fatalf("parse fixture: %v", err)
				}
				return wf
			}

			want := `build job step 0 checkout persist-credentials = "", want false`
			if got := checkoutCredentialProblems(fixture("")); !slices.Equal(got, []string{want}) {
				t.Fatalf("credential check = %v, want [%s]", got, want)
			}

			cleanup := "        with:\n          persist-credentials: false\n"
			if got := checkoutCredentialProblems(fixture(cleanup)); len(got) != 0 {
				t.Errorf("credential check = %v with persist-credentials: false, want none", got)
			}
		})
	}
}

func sortedKeys(nodes map[string]yaml.Node) []string {
	keys := make([]string, 0, len(nodes))
	for key := range nodes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
