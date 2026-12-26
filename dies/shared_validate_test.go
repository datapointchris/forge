package dies

import (
	"os"
	"strings"
	"testing"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/reconcile"
)

// The die writes the shared workflow into the shared-workflow repository and
// nowhere else, and reports a file there without forge's stamp rather than
// overwriting it.
func TestTheSharedWorkflowIsWrittenOnlyIntoTheSharedWorkflowRepository(t *testing.T) {
	other := fixture(t, stacks("shell"), nil)
	applyAll(t, other, SharedValidate{})
	if _, err := os.Stat(other.Path(ci.SharedValidatePath)); err == nil {
		t.Errorf("the die wrote %s into %s", ci.SharedValidatePath, other.Repo.Name)
	}

	shared := fixture(t, stacks("shell"), nil)
	shared.Repo.Owner, shared.Repo.Name, _ = strings.Cut(ci.SharedWorkflowsRepo, "/")
	applyAll(t, shared, SharedValidate{})
	written, err := os.ReadFile(shared.Path(ci.SharedValidatePath))
	if err != nil {
		t.Fatalf("the die wrote no %s into %s: %v", ci.SharedValidatePath, ci.SharedWorkflowsRepo, err)
	}
	if !strings.Contains(string(written), "workflow_call:") {
		t.Errorf("%s is not a called workflow:\n%s", ci.SharedValidatePath, written)
	}

	if err := os.WriteFile(shared.Path(ci.SharedValidatePath), []byte("name: by hand\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changes := reconcile.Assess(t.Context(), shared, SharedValidate{}).Changes
	if len(changes) != 1 || changes[0].Repair != reconcile.ByHand {
		t.Errorf("a hand-written %s drew %v, want one change apply cannot make", ci.SharedValidatePath, changes)
	}
}
