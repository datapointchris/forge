package ci

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func sharedWorkflow(t *testing.T) string {
	t.Helper()
	workflow, err := GenerateSharedValidate(os.DirFS("blocks"), testManifest(t))
	if err != nil {
		t.Fatalf("GenerateSharedValidate: %v", err)
	}
	return workflow
}

// nested is the recorded run's jobs as a release lists them, two calls deep:
// release.yml calls the repository's validate.yml, which calls the shared
// workflow.
func nested(api map[string]any, jobsPath string) map[string]any {
	api = maps.Clone(api)
	jobs := api[jobsPath].(map[string]any)["jobs"].([]any)
	prefixed := make([]any, len(jobs))
	for i, job := range jobs {
		named := maps.Clone(job.(map[string]any))
		named["name"] = "validate / validate / " + named["name"].(string)
		prefixed[i] = named
	}
	api[jobsPath] = map[string]any{"jobs": prefixed}
	return api
}

// A caller starts the job of each stack it declares, once per component, and
// no other stack's. A docker stack sets the hooks job up and runs no job of its
// own. An empty hook list skips the hooks job. A draft starts nothing. A
// release's push skips every job where already-passed finds a run that passed
// the tree, with the run's jobs named under the caller's jobs.
func TestACallerStartsOnlyTheJobsOfTheStacksItDeclares(t *testing.T) {
	workflow := sharedWorkflow(t)
	var parsed struct {
		On struct {
			WorkflowCall struct {
				Inputs map[string]any `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
		Jobs map[string]jobStart `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	for _, input := range sharedInputs {
		if _, ok := parsed.On.WorkflowCall.Inputs[input.name]; !ok {
			t.Errorf("workflow_call declares no input %s", input.name)
		}
	}
	if !strings.Contains(workflow, "component: ${{ fromJSON(inputs.components).go }}") {
		t.Error("the go job runs no matrix over the go components")
	}

	step := findStepIn(t, workflow)
	recorded := recordedAPI(t, step.title)
	jobsPath := "actions/runs/" + recordedRun + "/jobs?per_page=100"
	ready := pullRequestEvent("validate.yml", false, "ready_for_review")["github"]
	release := callerEvent("push", "release.yml")["github"]
	goAndDocker := map[string]any{"stacks": `["go", "docker"]`, "hooks": `["gitleaks", "hadolint"]`}
	for name, c := range map[string]struct {
		github  any
		inputs  map[string]any
		passed  func(t *testing.T) string
		started []string
	}{
		"a pull request declaring go and docker": {ready, goAndDocker, nil, []string{"go", HooksJob, AddedFindingsJob}},
		"a pull request declaring python with no hooks": {
			ready,
			map[string]any{"stacks": `["python"]`, "hooks": "[]"},
			nil,
			[]string{"python", "python-floors", AddedFindingsJob},
		},
		"a draft's event": {pullRequestEvent("validate.yml", true, "opened")["github"], goAndDocker, nil, nil},
		"a release whose tree its pull request's run passed": {release, goAndDocker, func(t *testing.T) string {
			return runAlreadyPassed(t, step, nested(recorded, jobsPath)).passed
		}, []string{AlreadyPassedJob}},
		"a release whose pull request's only run was a draft's": {release, goAndDocker, func(t *testing.T) string {
			api := maps.Clone(recorded)
			api[jobsPath] = map[string]any{"jobs": []any{
				map[string]any{"name": "Go tests and vulnerabilities", "conclusion": "skipped"},
				map[string]any{"name": step.title, "conclusion": "skipped"},
			}}
			return runAlreadyPassed(t, step, nested(api, jobsPath)).passed
		}, []string{AlreadyPassedJob, "go", HooksJob, AddedFindingsJob}},
	} {
		t.Run(name, func(t *testing.T) {
			passed := func() string { return c.passed(t) }
			event := map[string]any{"github": c.github, "inputs": c.inputs}
			if got := startedJobs(t, parsed.Jobs, event, passed, ""); !slices.Equal(got, sortedCopy(c.started)) {
				t.Errorf("started %v, want %v", got, sortedCopy(c.started))
			}
		})
	}
}
