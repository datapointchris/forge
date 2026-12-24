package ci

import (
	"maps"
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// A job that calls the generated workflow grants each scope that workflow's
// permissions name, or GitHub refuses the run at startup. A caller with a
// permissions block of its own gains each scope it lacks.
func TestEveryCallerGrantsEachScopeTheGeneratedWorkflowNames(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", nil, Gated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var generated struct {
		Permissions map[string]string `yaml:"permissions"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &generated); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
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
			if got := granted.Jobs["validate"].Permissions; !maps.Equal(got, generated.Permissions) {
				t.Errorf("the caller grants %v, and the workflow asks for %v:\n%s", got, generated.Permissions, written)
			}
		})
	}
}
