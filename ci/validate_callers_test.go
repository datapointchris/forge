package ci

import (
	"cmp"
	"maps"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A job that calls the generated workflow grants each scope that workflow and
// the shared workflow's jobs name, or GitHub refuses the run at startup. A
// caller with a permissions block of its own gains each scope it lacks. Each
// workflow reads the repo alone, the validate job grants the shared jobs what
// they ask, and only a cancel job, which runs one request, writes. The one
// OIDC token a job mints is the save of the main scope's caches, on main.
func TestEveryCallerGrantsEachScopeTheGeneratedWorkflowNames(t *testing.T) {
	caller, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", nil, Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	asked := map[string]string{}
	var validate map[string]string
	for _, workflow := range []string{caller, sharedWorkflow(t)} {
		var generated struct {
			Permissions map[string]string `yaml:"permissions"`
			Jobs        map[string]struct {
				Permissions map[string]string `yaml:"permissions"`
				Uses        string            `yaml:"uses"`
				Steps       []any             `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(workflow), &generated); err != nil {
			t.Fatalf("the workflow does not parse: %v", err)
		}
		if !maps.Equal(generated.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("the workflow grants every job %v, want contents: read alone", generated.Permissions)
		}
		maps.Copy(asked, generated.Permissions)
		for name, job := range generated.Jobs {
			if strings.HasPrefix(job.Uses, SharedValidateUses+"@") {
				validate = job.Permissions
				continue
			}
			for scope, access := range job.Permissions {
				if access != "write" {
					asked[scope] = cmp.Or(asked[scope], access)
					continue
				}
				asked[scope] = access
				if name == SaveMainCachesJob {
					runsOnlyTheCacheActions(t, name, job.Steps)
					continue
				}
				if scope == "id-token" {
					t.Errorf("%s mints an OIDC token, and only %s may", name, SaveMainCachesJob)
					continue
				}
				if !strings.HasPrefix(name, CancelJobPrefix) || len(job.Steps) != 1 {
					t.Errorf("%s holds %s: write beside %d steps, and only a cancel job's one request may write", name, scope, len(job.Steps))
				}
			}
		}
	}
	if !maps.Equal(validate, asked) {
		t.Errorf("the validate job grants the shared workflow %v, and its jobs ask for %v", validate, asked)
	}
	for name, caller := range map[string]string{
		"a caller with no permissions":    "jobs:\n  validate:\n    uses: ./" + WorkflowPath + "\n",
		"a caller granting contents only": "jobs:\n  validate:\n    permissions:\n      contents: read\n    uses: ./" + WorkflowPath + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			var granted struct {
				Jobs map[string]struct {
					Permissions map[string]string `yaml:"permissions"`
				} `yaml:"jobs"`
			}
			written := GrantValidateCallers(caller)
			if err := yaml.Unmarshal([]byte(written), &granted); err != nil {
				t.Fatalf("the caller does not parse: %v\n%s", err, written)
			}
			if got := granted.Jobs["validate"].Permissions; !maps.Equal(got, asked) {
				t.Errorf("the caller grants %v, and the workflow asks for %v:\n%s", got, asked, written)
			}
		})
	}
}

// runsOnlyTheCacheActions fails where a job holding a write scope or the push
// login runs a step of its own, or checks out the caller's code. Every step
// of such a job could mint what the job holds.
func runsOnlyTheCacheActions(t *testing.T, name string, steps []any) {
	t.Helper()
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		uses, _ := step["uses"].(string)
		with, _ := step["with"].(map[string]any)
		switch {
		case step["run"] != nil:
			t.Errorf("%s runs a script of its own, beside the push login it holds", name)
		case strings.HasPrefix(uses, "actions/checkout@") && with["repository"] == "${{ job.workflow_repository }}":
		case uses == "./.reusable-workflows/.github/actions/cache-save":
		default:
			t.Errorf("%s runs %q, beside the push login it holds", name, uses)
		}
	}
}
