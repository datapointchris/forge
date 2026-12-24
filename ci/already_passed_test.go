package ci

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// alreadyPassedStep is the already-passed job's title and the step that reads
// GitHub's API, as the workflow generated for components writes them.
func alreadyPassedStep(t *testing.T) (string, map[string]string, string) {
	t.Helper()
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", nil, Gated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		Jobs map[string]struct {
			Name  string `yaml:"name"`
			Steps []struct {
				ID  string            `yaml:"id"`
				Env map[string]string `yaml:"env"`
				Run string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	job := parsed.Jobs[AlreadyPassedJob]
	for _, step := range job.Steps {
		if step.ID == "find" {
			return job.Name, step.Env, step.Run
		}
	}
	t.Fatalf("no %s step writes the find output:\n%s", AlreadyPassedJob, workflow)
	return "", nil, ""
}

// The recorded merge of forge's pull request 36. Its tree is its second
// parent's, the pull request's head, whose run of validate.yml passed.
const (
	recordedMerge = "ffcac5c7628815d999c1471844802c31456cebaa"
	recordedHead  = "600f7a6f7e837a2fe130625ca2705d804c6b0f30"
	recordedRun   = "51511821071"
)

// recordedAPI is GitHub's answer to every read the step makes for the recorded
// merge, keyed as the stand-in curl reads it. The pull request's run lists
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
	jobs["jobs"] = append(jobs["jobs"].([]any), map[string]any{"name": title, "status": "completed", "conclusion": "skipped"})
	return map[string]any{
		"git/commits/" + recordedMerge:        read("merge-commit.json"),
		"commits/" + recordedMerge + "/pulls": read("pulls.json"),
		"git/commits/" + recordedHead:         read("pull-request-head-commit.json"),
		"actions/workflows/validate.yml/runs?head_sha=" + recordedHead + "&status=success&per_page=100": read("runs.json"),
		"actions/runs/" + recordedRun + "/jobs?per_page=100":                                            jobs,
	}
}

// alreadyPassedRun is one run of the step and what it left.
type alreadyPassedRun struct {
	passed string
	output string
	failed bool
}

// runAlreadyPassed runs the step's script for a push of recordedMerge, as the
// runner runs a step, with the stand-in curl answering from api.
func runAlreadyPassed(t *testing.T, env map[string]string, script string, api map[string]any) alreadyPassedRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed, and the step reads GitHub's answers with it")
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
	output := filepath.Join(temp, "output")
	cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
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
	for name, value := range env {
		if name == "GH_TOKEN" {
			value = "a-token"
		}
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, runErr := cmd.CombinedOutput()
	written, _ := os.ReadFile(output)
	passed, _ := strings.CutPrefix(strings.TrimSpace(string(written)), "passed=")
	return alreadyPassedRun{passed: passed, output: string(out), failed: runErr != nil}
}

// The step answers true on evidence that a run passed this tree with every job
// run: from a squash's pull request, or from a merge's second parent where the
// caller grants no read of pull requests. A refused read answers false, so
// every job runs. TestEveryJobSkipsADraftAndAPushWhoseTreeAlreadyPassed runs
// the merge, differing-tree and draft cases.
func TestTheStepAnswersPassedOnlyWhereARunPassedTheSameTree(t *testing.T) {
	title, env, script := alreadyPassedStep(t)
	recorded := recordedAPI(t, title)
	edited := func(edit func(map[string]any)) map[string]any {
		api := maps.Clone(recorded)
		edit(api)
		return api
	}
	for name, c := range map[string]struct {
		api  map[string]any
		want string
	}{
		"a squash, whose pull request the API names": {edited(func(api map[string]any) {
			api["git/commits/"+recordedMerge] = map[string]any{"sha": recordedMerge, "tree": map[string]any{"sha": "3bec6fccdfd57d5ba06169b2265ccc077699a69a"}, "parents": []any{map[string]any{"sha": "2badc33505b9c6eefa364950f679c017ef46aebf"}}}
		}), "true"},
		"a caller that grants no pull-requests read": {edited(func(api map[string]any) {
			delete(api, "commits/"+recordedMerge+"/pulls")
		}), "true"},
		"every read refused": {map[string]any{}, "false"},
		"a jobs read refused": {edited(func(api map[string]any) {
			delete(api, "actions/runs/"+recordedRun+"/jobs?per_page=100")
		}), "false"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runAlreadyPassed(t, env, script, c.api)
			if run.passed != c.want {
				t.Errorf("passed = %q, want %q:\n%s", run.passed, c.want, run.output)
			}
			if run.failed {
				t.Errorf("the step failed, where a refused read answers false:\n%s", run.output)
			}
		})
	}
}
