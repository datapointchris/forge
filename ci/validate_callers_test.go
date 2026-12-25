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
// its jobs name, or GitHub refuses the run at startup. A caller with a
// permissions block of its own gains each scope it lacks. The workflow itself
// reads the repo alone, and only a cancel job, which runs one request, writes.
func TestEveryCallerGrantsEachScopeTheGeneratedWorkflowNames(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", nil, Gated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var generated struct {
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []any             `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &generated); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	if !maps.Equal(generated.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("the workflow grants every job %v, want contents: read alone", generated.Permissions)
	}
	asked := maps.Clone(generated.Permissions)
	for name, job := range generated.Jobs {
		for scope, access := range job.Permissions {
			if access != "write" {
				asked[scope] = cmp.Or(asked[scope], access)
				continue
			}
			asked[scope] = access
			if !strings.HasPrefix(name, CancelJobPrefix) || len(job.Steps) != 1 {
				t.Errorf("%s holds %s: write beside %d steps, and only a cancel job's one request may write", name, scope, len(job.Steps))
			}
		}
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
