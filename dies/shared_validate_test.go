package dies

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/reconcile"
)

// calledBySharedValidate stands in for the workflows the shared workflow calls,
// with the inputs it passes, because jactionlint refuses a call to a file it
// cannot open.
var calledBySharedValidate = map[string]string{
	".github/workflows/image-build.yml": `name: Image build
on:
  workflow_call:
    inputs:
      image: {type: string, required: true}
      tags: {type: string, required: true}
      runs-on: {type: string, required: true}
      push: {type: boolean, default: false}
      context: {type: string, default: .}
      file: {type: string, default: ""}
      target: {type: string, default: ""}
      build-args: {type: string, default: ""}
jobs:
  build:
    runs-on: ubuntu-26.04
    steps:
      - run: echo built
`,
}

// The die writes the shared workflow into the shared-workflow repository and
// nowhere else, and reports a file there without forge's stamp rather than
// overwriting it.
func TestTheSharedWorkflowIsWrittenOnlyIntoTheSharedWorkflowRepository(t *testing.T) {
	other := fixture(t, stacks("shell"), nil)
	applyAll(t, other, SharedValidate{})
	if _, err := os.Stat(other.Path(ci.SharedValidatePath)); err == nil {
		t.Errorf("the die wrote %s into %s", ci.SharedValidatePath, other.Repo.Name)
	}

	shared := fixture(t, stacks("shell"), calledBySharedValidate)
	shared.Repo.Owner, shared.Repo.Name, _ = strings.Cut(ci.SharedWorkflowsRepo, "/")
	applyAll(t, shared, SharedValidate{})
	if _, err := os.Stat(shared.Path(ci.SharedValidatePath)); err != nil {
		t.Fatalf("the die wrote no %s into %s: %v", ci.SharedValidatePath, ci.SharedWorkflowsRepo, err)
	}

	if err := os.WriteFile(shared.Path(ci.SharedValidatePath), []byte("name: by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// On a runner without jactionlint, the render is also unmeasured.
	changes := slices.DeleteFunc(reconcile.Assess(t.Context(), shared, SharedValidate{}).Changes,
		func(c reconcile.Change) bool { return c.Verdict == reconcile.Unknown })
	if len(changes) != 1 || changes[0].Repair != reconcile.ByHand {
		t.Errorf("a hand-written %s drew %v, want one change apply cannot make", ci.SharedValidatePath, changes)
	}
}
