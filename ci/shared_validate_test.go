package ci

import (
	"fmt"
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

// with is inputs and the extra entries, in a new map.
func with(inputs map[string]any, extra ...string) map[string]any {
	inputs = maps.Clone(inputs)
	for i := 0; i < len(extra); i += 2 {
		inputs[extra[i]] = extra[i+1]
	}
	return inputs
}

// A caller starts the job of each stack it declares, and no other stack's. A
// docker stack sets the hooks job up and runs no job of its own. An empty hook
// list skips the hooks job. A draft starts nothing. A release's push skips
// every job where already-passed finds a run of the caller's workflow that
// passed the tree, with the run's jobs named under the caller's jobs. A
// fixture names its own file, so a passed run of the repository's validate.yml
// skips none of its jobs. A caller naming a cache registry restores its
// caches in every job. Only a call asking for the main scope's caches alone
// saves them, on main, and it starts no other job, a release's included. Only
// the caller's own pull request runs cancel each other, and a call for the
// caches alone is grouped apart from the validation beside it.
func TestACallerStartsOnlyTheJobsOfTheStacksItDeclares(t *testing.T) {
	workflow := sharedWorkflow(t)
	var parsed struct {
		Concurrency struct {
			Group string `yaml:"group"`
		} `yaml:"concurrency"`
		Jobs map[string]jobStart `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}

	step := findStepIn(t, workflow)
	recorded := recordedAPI(t, step.title)
	jobsPath := "actions/runs/" + recordedRun + "/jobs?per_page=100"
	ready := pullRequestEvent("validate.yml", false, "ready_for_review")["github"]
	release := callerEvent("push", "release.yml")["github"]
	goAndDocker := map[string]any{"stacks": `["go", "docker"]`, "hooks": `["gitleaks", "hadolint"]`, callerWorkflowFile: "validate.yml"}
	hosted := map[string]any{"runs-on": `["ubuntu-26.04"]`}
	cached := with(goAndDocker, CacheRegistryInput, "registry.example:5000")
	cachesOnly := maps.Clone(cached)
	cachesOnly[MainCachesOnlyInput] = true
	ownPush := callerEvent("push", "validate.yml")["github"]
	for name, c := range map[string]struct {
		github  any
		inputs  map[string]any
		passed  func(t *testing.T) string
		started []string
	}{
		"a pull request declaring go and docker": {ready, goAndDocker, nil, []string{"go", HooksJob, AddedFindingsJob}},
		"a pull request naming a stack smoke and an image": {
			ready,
			with(goAndDocker, StackSmokeInput, `{"compose-file": "compose.yaml"}`, ImageBuildsInput, `[{"image": "ghcr.io/owner/app"}]`),
			nil,
			[]string{"go", HooksJob, AddedFindingsJob, StackSmokeJob, ImageBuildJob},
		},
		"a pull request leaving the image builds at their default": {ready, with(goAndDocker, ImageBuildsInput, "[]"), nil, []string{"go", HooksJob, AddedFindingsJob}},
		"a pull request declaring python with no hooks": {
			ready,
			map[string]any{"stacks": `["python"]`, "hooks": "[]"},
			nil,
			[]string{"python", "python-floors", AddedFindingsJob},
		},
		"a draft's event":                        {pullRequestEvent("validate.yml", true, "opened")["github"], goAndDocker, nil, nil},
		"a pull request naming a cache registry": {ready, cached, nil, []string{"go", HooksJob, AddedFindingsJob}},
		"a release naming a cache registry, whose tree its pull request's run passed": {release, cached, func(t *testing.T) string {
			return runAlreadyPassedFor(t, step, nested(recorded, jobsPath), with(hosted, callerWorkflowFile, "validate.yml")).passed
		}, []string{AlreadyPassedJob}},
		"validate.yml's own push run asking for the main scope's caches alone": {ownPush, cachesOnly, nil, []string{SaveMainCachesJob, WarmMainCachesJob}},
		"a push asking for the main scope's caches alone, with a stack smoke and an image": {
			ownPush,
			with(cachesOnly, StackSmokeInput, `{"compose-file": "compose.yaml"}`, ImageBuildsInput, `[{"image": "ghcr.io/owner/app"}]`),
			nil,
			[]string{SaveMainCachesJob, WarmMainCachesJob},
		},
		"a pull request asking for the main scope's caches alone":                 {ready, cachesOnly, nil, nil},
		"a push asking for the main scope's caches alone, with no registry named": {ownPush, with(cachesOnly, CacheRegistryInput, ""), nil, nil},
		"a release whose tree its pull request's run passed": {release, goAndDocker, func(t *testing.T) string {
			return runAlreadyPassedFor(t, step, nested(recorded, jobsPath), with(hosted, callerWorkflowFile, "validate.yml")).passed
		}, []string{AlreadyPassedJob}},
		"a release whose pull request's only run was a draft's": {release, goAndDocker, func(t *testing.T) string {
			api := maps.Clone(recorded)
			api[jobsPath] = map[string]any{"jobs": []any{
				map[string]any{"name": "Go tests and vulnerabilities", "conclusion": "skipped"},
				map[string]any{"name": step.title, "conclusion": "skipped"},
			}}
			return runAlreadyPassedFor(t, step, nested(api, jobsPath), with(hosted, callerWorkflowFile, "validate.yml")).passed
		}, []string{AlreadyPassedJob, "go", HooksJob, AddedFindingsJob}},
		"a release's fixture, whose tree the repository's validate.yml passed": {release, with(goAndDocker, callerWorkflowFile, "fixtures.yml"), func(t *testing.T) string {
			api := nested(recorded, jobsPath)
			api["actions/workflows/fixtures.yml/runs?head_sha="+recordedHead+"&status=success&per_page=100"] = map[string]any{
				"workflow_runs": []any{map[string]any{"id": 51511821072, "display_title": "ci: run the fixtures on the branch head"}},
			}
			return runAlreadyPassedFor(t, step, api, with(hosted, callerWorkflowFile, "fixtures.yml")).passed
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

	for caller, want := range map[string]string{"validate.yml": "validate-7", "checks.yml": "validate-4242"} {
		event := pullRequestEvent(caller, false, "synchronize")
		event["inputs"] = map[string]any{callerWorkflowFile: "validate.yml"}
		if group := interpolate(t, parsed.Concurrency.Group, event); group != want {
			t.Errorf("a pull request's run of %s is grouped as %q, want %q", caller, group, want)
		}
	}
	for name, c := range map[string]struct {
		inputs map[string]any
		want   string
	}{
		"the validation":                       {cached, "validate-4242"},
		"the call for the main scope's caches": {cachesOnly, "validate-4242-" + MainCachesJob},
	} {
		event := callerEvent("push", "validate.yml")
		event["inputs"] = c.inputs
		if group := interpolate(t, parsed.Concurrency.Group, event); group != c.want {
			t.Errorf("%s on validate.yml's own push run is grouped as %q, want %q", name, group, c.want)
		}
	}
}

// Each component a caller lists under a stack gets that stack's jobs, named as
// Generate names the component's own jobs, and no stack's jobs read another
// stack's list. already-passed, the cancel jobs and fleet's readers find a job
// by its name.
func TestEachComponentGetsTheJobsGenerateNamesForIt(t *testing.T) {
	var shared struct {
		Jobs map[string]struct {
			Name     string `yaml:"name"`
			Strategy struct {
				Matrix struct {
					Component string `yaml:"component"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(sharedWorkflow(t)), &shared); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	_, jobs, _, err := stackBlocks(os.DirFS("blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stack := range jobs {
		t.Run(stack, func(t *testing.T) {
			inputs := map[string]any{
				"components": fmt.Sprintf(`{%q: [{"dir": "."}, {"dir": "api"}], "elsewhere": [{"dir": "other"}]}`, stack),
				"runs-on":    hostedRunner(t).labelsJSON(),
			}
			var got []string
			for _, job := range shared.Jobs {
				if job.Strategy.Matrix.Component == "" {
					continue
				}
				entries, _ := evaluate(t, bareExpression(job.Strategy.Matrix.Component), map[string]any{"inputs": inputs}).([]any)
				for _, entry := range entries {
					got = append(got, interpolate(t, job.Name, map[string]any{"inputs": inputs, "matrix": map[string]any{"component": entry}}))
				}
			}
			if want := generatedJobNames(t, stack); !slices.Equal(sortedCopy(got), want) {
				t.Errorf("the shared jobs for %s components at . and api are %v, want Generate's %v", stack, sortedCopy(got), want)
			}
		})
	}
}

// generatedJobNames is the name of each job Generate writes for components of
// stack at the root and in api, other than the jobs every workflow carries.
func generatedJobNames(t *testing.T, stack string) []string {
	t.Helper()
	components := comps(stack, ".", stack, "api")
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", keepWhole(components, nil), Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		Jobs map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	var names []string
	for id, job := range parsed.Jobs {
		if id != ValidateJob && id != HooksJob && !strings.HasPrefix(id, CancelJobPrefix) {
			names = append(names, job.Name)
		}
	}
	return sortedCopy(names)
}
