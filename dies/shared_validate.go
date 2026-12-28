package dies

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/reconcile"
)

// SharedValidate renders the standard CI blocks once, into a workflow that a
// repository's validate.yml can call.
//
// The ci die renders the same blocks into each repository with its facts
// written in. Here the facts are the shared workflow's inputs, so a caller
// passes its stacks, components, hooks and runner labels, and the jobs live in
// one file of ci.SharedWorkflowsRepo.
//
// Only that repository is applicable. A committed file that differs from the
// render is drift that apply rewrites, so `forge repos plan shared-validate`
// exits 1 on it. A file at the path without forge's stamp is reported and left
// alone.
type SharedValidate struct{}

func (SharedValidate) Name() string { return "shared-validate" }

func (SharedValidate) Description() string {
	return "Render the standard CI blocks once into " + ci.SharedWorkflowsRepo + "'s " + ci.SharedValidatePath +
		", a workflow a repository's validate.yml can call, passing its stacks, components, hooks and runner labels."
}

func (SharedValidate) Tags() []string {
	return []string{"ci", "actions", "standardization", "golden-path", "reusable-workflows"}
}

type sharedValidateState struct {
	applicable bool
	reason     string
	file       generatedFile
	blockers   []reconcile.Change
}

func (s sharedValidateState) Summary() string {
	switch {
	case !s.applicable:
		return s.reason
	case anyUnmeasured(s.blockers):
		return ci.SharedValidatePath + " not checked"
	}
	return ci.SharedValidatePath + " current"
}

func (SharedValidate) Observe(ctx context.Context, t reconcile.Target) (reconcile.Observation, error) {
	if t.Repo.Owner+"/"+t.Repo.Name != ci.SharedWorkflowsRepo {
		return sharedValidateState{reason: "not " + ci.SharedWorkflowsRepo + ", which holds the shared workflows"}, nil
	}
	if !t.Versioned() {
		return sharedValidateState{reason: "not a git repo, so no workflow would run"}, nil
	}
	blocksFS, err := subFS(t.Assets.CI, ".")
	if err != nil {
		return nil, err
	}
	wanted, err := ci.GenerateSharedValidate(blocksFS, t.Assets.Manifest)
	if err != nil {
		return nil, err
	}

	root := t.Repo.Path
	state := sharedValidateState{applicable: true, file: readGenerated(root, ci.SharedValidatePath, wanted)}
	if handWritten(root, ci.SharedValidatePath) {
		state.blockers = append(state.blockers, blockerWithFix(ci.SharedValidatePath,
			fmt.Sprintf("%s has no %s stamp; expected the file forge renders", ci.SharedValidatePath, stampMark),
			"move what it holds that forge does not render into another workflow, delete it, then run `forge repos apply shared-validate`"))
	}
	if unexpandedPlaceholder(wanted) {
		state.blockers = append(state.blockers, blockerWithFix("rendered shared workflow",
			"the workflow forge would write has an unfilled {{ placeholder; expected every placeholder filled",
			"fix the block in forge, because nothing in this repo fills it"))
	}

	// The repository is public, so its lint config declares the hosted image
	// alone. Every runs-on here is an expression, which jactionlint does not
	// read as a label.
	lintConfig := ci.ActionlintConfig(t.Assets.Manifest, ci.Hosted(t.Assets.Manifest))
	finding, err := lintWorkflowAt(ctx, ci.SharedValidatePath, wanted, lintConfig, calledWorkflows(root, wanted))
	switch {
	case err != nil:
		state.blockers = append(state.blockers, notValidated("rendered shared workflow", err))
	case finding != "":
		state.blockers = append(state.blockers, actionlintFinding(ctx, "jactionlint", ci.SharedValidatePath, finding, t.Assets.Manifest))
	}
	return state, nil
}

// localWorkflowCallRE matches a job's call of a workflow in its own
// repository, by $/ or ./, capturing the called file's path from the root.
var localWorkflowCallRE = regexp.MustCompile(`(?m)^\s+uses: (?:\$|\.)/(\.github/workflows/\S+)\s*$`)

// calledWorkflows is each workflow that workflow calls in its own repository,
// as root holds it, by its path from the root. A file root lacks is left out,
// so jactionlint reports the call to it.
func calledWorkflows(root, workflow string) map[string]string {
	called := map[string]string{}
	for _, match := range localWorkflowCallRE.FindAllStringSubmatch(workflow, -1) {
		if data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(match[1]))); err == nil {
			called[match[1]] = string(data)
		}
	}
	return called
}

func (SharedValidate) Diff(_ reconcile.Target, observed reconcile.Observation) ([]reconcile.Change, error) {
	state, ok := observed.(sharedValidateState)
	if !ok {
		return nil, fmt.Errorf("shared-validate: unexpected observation %T", observed)
	}
	if !state.applicable {
		return nil, nil
	}
	changes := state.blockers
	if hasItem(state.blockers, state.file.rel) {
		return changes, nil
	}
	if change, drifted := state.file.change(); drifted {
		changes = append(changes, change)
	}
	return changes, nil
}

func (d SharedValidate) Perform(ctx context.Context, t reconcile.Target, change reconcile.Change) (reconcile.Outcome, error) {
	observed, err := d.Observe(ctx, t)
	if err != nil {
		return reconcile.Outcome{}, err
	}
	state, ok := observed.(sharedValidateState)
	if !ok {
		return reconcile.Outcome{}, fmt.Errorf("shared-validate: unexpected observation %T", observed)
	}
	switch {
	case !state.applicable || change.Item != state.file.rel:
		return reconcile.Outcome{Change: change, Status: reconcile.Refused, Message: "the shared-validate die writes no " + change.Item + " here"}, nil
	case hasItem(state.blockers, state.file.rel):
		return reconcile.Outcome{Change: change, Status: reconcile.Refused, Message: "a hand-written " + state.file.rel + " appeared since the plan"}, nil
	case state.file.matches():
		return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
	}
	if err := writeGenerated(t.Repo.Path, state.file); err != nil {
		return reconcile.Outcome{}, err
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "wrote " + state.file.rel}, nil
}
