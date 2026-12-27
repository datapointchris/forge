package ci

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// findStep is the already-passed job's title and the step that reads GitHub's
// API, as the workflow generated for components writes them.
type findStep struct {
	title string
	env   map[string]string
	run   string
	shell string
}

func alreadyPassedStep(t *testing.T) findStep {
	t.Helper()
	workflow, err := GenerateSharedValidate(os.DirFS("blocks"), testManifest(t))
	if err != nil {
		t.Fatalf("GenerateSharedValidate: %v", err)
	}
	return findStepIn(t, workflow)
}

// findStepIn is the already-passed job's title and its find step in workflow.
func findStepIn(t *testing.T, workflow string) findStep {
	t.Helper()
	var parsed struct {
		Jobs map[string]struct {
			Name  string `yaml:"name"`
			Steps []struct {
				ID    string            `yaml:"id"`
				Env   map[string]string `yaml:"env"`
				Run   string            `yaml:"run"`
				Shell string            `yaml:"shell"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	job := parsed.Jobs[AlreadyPassedJob]
	for _, step := range job.Steps {
		if step.ID == "find" {
			return findStep{title: job.Name, env: step.Env, run: step.Run, shell: step.Shell}
		}
	}
	t.Fatalf("no %s step writes the find output:\n%s", AlreadyPassedJob, workflow)
	return findStep{}
}

// shellCommands is how a Linux runner starts a step's script for each shell a
// step names, as GitHub documents it. A step naming none runs on bash without
// pipefail.
var shellCommands = map[string][]string{
	"":     {"bash", "-e"},
	"bash": {"bash", "--noprofile", "--norc", "-eo", "pipefail"},
}

// The recorded merge of forge's pull request 36, and its second parent, the
// pull request's head. The head's run of validate.yml checked out
// recordedTested, the pull request merged into its base, and passed. All three
// commits hold one tree.
const (
	recordedMerge  = "ffcac5c7628815d999c1471844802c31456cebaa"
	recordedParent = "2badc33505b9c6eefa364950f679c017ef46aebf"
	recordedHead   = "600f7a6f7e837a2fe130625ca2705d804c6b0f30"
	recordedTested = "7500fbc499fc81dadb3144849fbaf539b2e15394"
	recordedRun    = "51511821071"
)

// recordedAPI is GitHub's answer to every read the step makes for the recorded
// merge, keyed as the stand-in curl reads it. The run's title records the
// commit it tested, as the workflow's run-name writes it. The run lists
// already-passed as skipped, as a pull request's run of this workflow does.
func recordedAPI(t *testing.T, title string) map[string]any {
	t.Helper()
	read := func(name string) any {
		data, err := os.ReadFile(filepath.Join("testdata", "already-passed", name))
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(data, &value); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return value
	}
	jobs := read("jobs.json").(map[string]any)
	jobs["jobs"] = append(jobs["jobs"].([]any),
		map[string]any{"name": title, "status": "completed", "conclusion": "skipped"},
		map[string]any{"name": cancelJobTitlePrefix + "go fails", "status": "completed", "conclusion": "skipped"})
	runs := read("runs.json").(map[string]any)
	run := runs["workflow_runs"].([]any)[0].(map[string]any)
	run["display_title"] = run["display_title"].(string) + " (tests " + recordedTested + ")"
	return map[string]any{
		"git/commits/" + recordedMerge:                      read("merge-commit.json"),
		"commits/" + recordedMerge + "/pulls":               read("pulls.json"),
		"git/commits/" + recordedTested:                     read("tested-merge-commit.json"),
		"compare/" + recordedParent + "..." + recordedMerge: read("compare.json"),
		"actions/workflows/validate.yml/runs?head_sha=" + recordedHead + "&status=success&per_page=100": runs,
		"actions/runs/" + recordedRun + "/jobs?per_page=100":                                            jobs,
	}
}

// withJobs is the recorded run's jobs with extra listed after them.
func withJobs(recorded map[string]any, extra ...any) map[string]any {
	jobs := recorded["actions/runs/"+recordedRun+"/jobs?per_page=100"].(map[string]any)["jobs"].([]any)
	return map[string]any{"jobs": append(slices.Clone(jobs), extra...)}
}

// alreadyPassedRun is one run of the step and what it left.
type alreadyPassedRun struct {
	passed string
	output string
	failed bool
}

// runAlreadyPassed runs the step's script for a push of recordedMerge, on the
// shell the step names and as the runner starts it, with the stand-in curl
// answering from api. In the shared workflow, the caller's inputs are the
// defaults on a hosted image.
func runAlreadyPassed(t *testing.T, step findStep, api map[string]any) alreadyPassedRun {
	t.Helper()
	return runAlreadyPassedFor(t, step, api, map[string]any{"runs-on": `["ubuntu-26.04"]`, callerWorkflowFile: "validate.yml"})
}

// runAlreadyPassedFor is runAlreadyPassed with the shared workflow's caller
// passing inputs.
func runAlreadyPassedFor(t *testing.T, step findStep, api, inputs map[string]any) alreadyPassedRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed, and the step reads GitHub's answers with it")
	}
	shell, ok := shellCommands[step.shell]
	if !ok {
		t.Fatalf("the step runs on shell %q, and the test knows no command GitHub starts it with", step.shell)
	}
	stand, err := filepath.Abs("testdata/already-passed")
	if err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	answers, err := json.Marshal(api)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temp, "api.json"), answers, 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(temp, "step.sh")
	if err := os.WriteFile(script, []byte(step.run), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(temp, "output")
	cmd := exec.CommandContext(t.Context(), shell[0], append(shell[1:], script)...)
	cmd.Dir = temp
	cmd.Env = append(os.Environ(),
		"PATH="+stand+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GITHUB_API="+filepath.Join(temp, "api.json"),
		"FAKE_GITHUB_API_CALLS="+filepath.Join(temp, "calls"),
		"GITHUB_API_URL=https://api.github.com",
		"GITHUB_SERVER_URL=https://github.com",
		"GITHUB_REPOSITORY=datapointchris/forge",
		"GITHUB_SHA="+recordedMerge,
		"GITHUB_OUTPUT="+output,
		"GITHUB_STEP_SUMMARY="+filepath.Join(temp, "summary"),
	)
	caller := map[string]any{"inputs": inputs}
	for name, value := range step.env {
		switch {
		case name == "GH_TOKEN":
			value = "a-token"
		case strings.Contains(value, "${{"):
			value = interpolate(t, value, caller)
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, runErr := cmd.CombinedOutput()
	written, _ := os.ReadFile(output)
	passed, _ := strings.CutPrefix(strings.TrimSpace(string(written)), "passed=")
	return alreadyPassedRun{passed: passed, output: string(out), failed: runErr != nil}
}

// The step answers true only on evidence that a run tested a commit holding
// this tree with every job run: from a squash's pull request, or from a
// merge's second parent where the caller grants no read of pull requests. A
// run that tested another tree, or recorded none, counts for nothing. A push
// that changed a file a hosted cache is keyed on runs every job. A refused
// read answers false and is named. TestEveryJobSkipsADraftAndAPushWhoseTreeAlreadyPassed
// runs the merge, differing-tree and draft cases.
func TestTheStepAnswersPassedOnlyWhereARunPassedTheSameTree(t *testing.T) {
	step := alreadyPassedStep(t)
	recorded := recordedAPI(t, step.title)
	edited := func(edit func(map[string]any)) map[string]any {
		api := maps.Clone(recorded)
		edit(api)
		return api
	}
	runsOf := func(title string) map[string]any {
		return map[string]any{"workflow_runs": []any{map[string]any{"id": 51511821071, "display_title": title}}}
	}
	runsPath := "actions/workflows/validate.yml/runs?head_sha=" + recordedHead + "&status=success&per_page=100"
	for name, c := range map[string]struct {
		api  map[string]any
		want string
		says string
	}{
		"a squash, whose pull request the API names": {api: edited(func(api map[string]any) {
			api["git/commits/"+recordedMerge] = map[string]any{"sha": recordedMerge, "tree": map[string]any{"sha": "3bec6fccdfd57d5ba06169b2265ccc077699a69a"}, "parents": []any{map[string]any{"sha": recordedParent}}}
		}), want: "true"},
		"a caller that grants no pull-requests read": {api: edited(func(api map[string]any) {
			delete(api, "commits/"+recordedMerge+"/pulls")
		}), want: "true"},
		"a run that tested a merge holding another tree, from a head holding this one": {api: edited(func(api map[string]any) {
			api["git/commits/"+recordedTested] = map[string]any{"sha": recordedTested, "tree": map[string]any{"sha": "0123456789abcdef0123456789abcdef01234567"}}
		}), want: "false", says: "holds another tree"},
		"a run whose title records no commit it tested": {api: edited(func(api map[string]any) {
			api[runsPath] = runsOf("feat: a pull request's title")
		}), want: "false", says: "records no commit it tested"},
		"a push that changed a file a hosted cache is keyed on": {api: edited(func(api map[string]any) {
			api["compare/"+recordedParent+"..."+recordedMerge] = map[string]any{"files": []any{map[string]any{"filename": "ci/generate.go"}, map[string]any{"filename": "go.sum"}}}
		}), want: "false", says: "changed go.sum"},
		"a thin caller's run, where the shared workflow skipped each stack the caller does not declare": {api: edited(func(api map[string]any) {
			api["actions/runs/"+recordedRun+"/jobs?per_page=100"] = withJobs(recorded, map[string]any{"name": "validate / Python tests", "conclusion": "skipped"})
		}), want: "true"},
		"a private repo's run, which skips the caller's job for the main scope's caches": {api: edited(func(api map[string]any) {
			api["actions/runs/"+recordedRun+"/jobs?per_page=100"] = withJobs(recorded, map[string]any{"name": MainCachesJob, "conclusion": "skipped"})
		}), want: "true"},
		"a run where a job of the caller's own skipped": {api: edited(func(api map[string]any) {
			api["actions/runs/"+recordedRun+"/jobs?per_page=100"] = withJobs(recorded, map[string]any{"name": "Deploy on main", "conclusion": "skipped"})
		}), want: "false", says: "a job in it did not pass"},
		"a draft's run, where every job skipped": {api: edited(func(api map[string]any) {
			api["actions/runs/"+recordedRun+"/jobs?per_page=100"] = map[string]any{"jobs": []any{
				map[string]any{"name": "validate / Go tests and vulnerabilities", "conclusion": "skipped"},
				map[string]any{"name": "validate / " + step.title, "conclusion": "skipped"},
			}}
		}), want: "false", says: "a job in it did not pass"},
		"every read refused": {api: map[string]any{}, want: "false"},
		"a jobs read refused": {api: edited(func(api map[string]any) {
			delete(api, "actions/runs/"+recordedRun+"/jobs?per_page=100")
		}), want: "false", says: "the jobs of run " + recordedRun + " went unread"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runAlreadyPassed(t, step, c.api)
			if run.passed != c.want {
				t.Errorf("passed = %q, want %q:\n%s", run.passed, c.want, run.output)
			}
			if !strings.Contains(run.output, c.says) {
				t.Errorf("the step's log does not say %q:\n%s", c.says, run.output)
			}
			if run.failed {
				t.Errorf("the step failed, where a refused read answers false:\n%s", run.output)
			}
		})
	}
}
