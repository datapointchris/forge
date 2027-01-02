package cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"

	"github.com/datapointchris/goclikit"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/dies"
	"github.com/datapointchris/forge/reconcile"
)

// reconcileNoun is one kind of target and the four verbs over it.
//
// Two nouns, one implementation. Two front doors on one dataset have to spell
// everything identically, and a factory is how that stays true without anyone
// checking: repos and directories cannot drift in flag names,
// exit codes or output shape, because there is one of each.
//
// Flags live on the value rather than in package globals. One package-level
// &reposFilterNames shared by the four commands under a noun works while there
// is one noun, and silently crosses over the moment there are two.
type reconcileNoun struct {
	// name is the word typed: `forge repos`, `forge directories`.
	name string
	// one and many name what a row counts, for the confirmation's scale line.
	one, many string
	short     string
	long      string
	// member is one target's name, as the verbs' examples pass it to -F.
	member string
	// resolve answers which targets this noun addresses, and the registry the
	// dies read fleet-level facts from. It selects through selectRepos, so a
	// name that matches nothing gets one refusal whichever verb it was typed
	// under.
	//
	// It takes the command because the registry is read through it: loadRepos
	// refuses one that has not declared -c, which is what keeps the flag on the
	// commands that honor it and off the ones that do not.
	resolve func(cmd *cobra.Command, names []string) ([]config.Repo, *config.SyncerConfig, error)
	// only are verbs this noun has and the other does not. The asymmetry is
	// deliberate and small: exec sweeps repos, run executes a directory's hooks
	// because nothing else will. Declared here so both stay visible in one place
	// rather than being attached from whichever file happens to define them.
	//
	// Built from the noun rather than referencing it: run needs the same
	// selection and flags these four use, and a verb reaching back for the
	// package variable is an initialization cycle the compiler rejects.
	only func(*reconcileNoun) []*cobra.Command
	// checkouts declares --checkout on the noun. Only repos sets it, because a
	// maintained directory is not a git repo and so has no worktree.
	checkouts bool
	// scope names the set the default selection takes, and what it leaves out,
	// for list to print on stderr beside the names. A noun that takes everything
	// declared uses it to say where an empty set was looked for.
	scope func(registry []config.Repo, selected int) []string

	filterNames []string
	asJSON      bool
	yes         bool
	// all prints converged rows, which check and plan otherwise leave out.
	all bool
}

// command builds the noun's whole subtree.
func (n *reconcileNoun) command() *cobra.Command {
	verb := "forge " + n.name + " "
	example := "  # What apply would change, across every one of the " + n.many + "\n" +
		"  " + verb + "plan\n" +
		"\n" +
		"  # What only a person can settle\n" +
		"  " + verb + "check\n" +
		"\n" +
		"  # Make one die's changes on one " + n.one + "\n" +
		"  " + verb + "apply precommit -F " + n.member
	if n.checkouts {
		example += "\n\n" +
			"  # The same, in the worktree this shell stands in\n" +
			"  " + verb + "apply precommit --checkout ."
	}
	root := goclikit.AsNamespace(&cobra.Command{
		Use:     n.name,
		Short:   n.short,
		Long:    n.long,
		Example: example,
	})
	// Every verb under either noun resolves its targets from the registry, so
	// the flag belongs to the namespace rather than being repeated on each.
	addRegistryFlag(root)
	if n.checkouts {
		addCheckoutFlag(root)
	}

	check := &cobra.Command{
		Use:   "check [die]",
		Short: "Report what is wrong, which apply cannot fix",
		Long: `Report the findings a die measures and cannot repair: a hand-written
pipeline, an unmarked custom hook, a missing CLAUDE.md. Each needs a person,
so check exits 3 when it finds one and never 1.

Only rows with a finding print. A row with several findings lists each
beneath it, and --all prints the converged rows too. -F narrows to the named
` + n.many + `, and a die name to that one die.

Drift apply would repair is plan's answer, not this one.`,
		Example: "  # What needs a person in every selected " + n.one + "\n" +
			"  " + verb + "check\n" +
			"\n" +
			"  # What one die finds in one " + n.one + "\n" +
			"  " + verb + "check precommit -F " + n.member + "\n" +
			"\n" +
			"  # Every row for one " + n.one + ", the converged ones included\n" +
			"  " + verb + "check --all -F " + n.member + "\n" +
			"\n" +
			"  # The findings, for a script\n" +
			"  " + verb + "check --json",
		Args:              atMostOneDie,
		ValidArgsFunction: completeDieNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			return n.runReconcile(cmd, args, reconcile.LensCheck)
		},
	}

	plan := &cobra.Command{
		Use:   "plan [die]",
		Short: "Report what apply would change, writing nothing",
		Long: `Report every change apply would make, and write nothing. plan is apply's
walk stopped before its last step, so what it prints is what apply acts on.

One die reads another's output. precommit writes the pre-commit config. ci
takes its workflow's hook steps from that config. plan measures ci against the
config on disk. apply measures ci again where precommit wrote, so one apply adds
a hook and the workflow step that runs it.

Only rows with a pending change print. A row with several changes lists each
beneath it, and --all prints the converged rows too.

Exits 1 when a change is pending, which is plan's answer rather than a failure.`,
		Example: "  # What apply would change in every selected " + n.one + "\n" +
			"  " + verb + "plan\n" +
			"\n" +
			"  # What one die would change in one " + n.one + ", before applying it\n" +
			"  " + verb + "plan precommit -F " + n.member + "\n" +
			"\n" +
			"  # The pending changes, for a script\n" +
			"  " + verb + "plan --json",
		Args:              atMostOneDie,
		ValidArgsFunction: completeDieNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			return n.runReconcile(cmd, args, reconcile.LensPlan)
		},
	}

	apply := &cobra.Command{
		Use:   "apply [die]",
		Short: "Make the pending changes",
		Long: `Make the changes plan reported.

Where precommit writes a repo's pre-commit config, ci is measured there again
before it performs. Its row prints again when that measurement differs from the
plan. So one apply lands a new hook and the workflow step that runs it.

Naming a die applies that one. Omitting it applies them all, which is the other
half of the terraform loop and is gated by a confirmation rather than by being
untypeable — the plan printed above the prompt is what you are confirming.

apply makes only the changes plan prints. It never acts on a finding that
check reports for a person to fix, whether or not a die was named.`,
		Example: "  # Make one die's changes in one " + n.one + "\n" +
			"  " + verb + "apply precommit -F " + n.member + "\n" +
			"\n" +
			"  # Make one die's changes in every selected " + n.one + ", without a prompt\n" +
			"  " + verb + "apply precommit\n" +
			"\n" +
			"  # Make every die's changes, confirming from a script rather than a prompt\n" +
			"  " + verb + "apply --yes",
		Args:              atMostOneDie,
		ValidArgsFunction: completeDieNames,
		RunE:              n.runApply,
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List the " + n.many + " a verb would act on",
		Long: `List the selected ` + n.many + `.

List is its own question — "which ` + n.many + `" — and not the same one as "what
would change", which is ` + "`plan`" + `.`,
		Example: "  # Which " + n.many + " a verb with no -F acts on\n" +
			"  " + verb + "list\n" +
			"\n" +
			"  # Whether -F reaches one " + n.one + ", for a script\n" +
			"  " + verb + "list -F " + n.member + " --json",
		Args: cobra.NoArgs,
		RunE: n.runList,
	}

	for _, cmd := range []*cobra.Command{check, plan, apply, list} {
		cmd.Flags().StringSliceVarP(&n.filterNames, "filter", "F", nil,
			"comma-separated "+n.one+" names to include")
		cmd.Flags().BoolVar(&n.asJSON, "json", false, "output as JSON to stdout")
		root.AddCommand(cmd)
	}
	apply.Flags().BoolVar(&n.yes, "yes", false, "skip the confirmation when no die is named")
	for _, cmd := range []*cobra.Command{check, plan} {
		cmd.Flags().BoolVarP(&n.all, "all", "a", false, "print converged rows too")
	}

	if n.only != nil {
		for _, cmd := range n.only(n) {
			root.AddCommand(cmd)
		}
	}

	return root
}

// selected is resolve for a verb that acts, where an empty selection is an
// error. Separate from targets because the verbs that need no die — `run` and
// `exec` — must answer a typo the same way the ones that do already answer it,
// and they would otherwise pay for assets they never read.
func (n *reconcileNoun) selected(cmd *cobra.Command) ([]config.Repo, *config.SyncerConfig, error) {
	selected, cfg, err := n.resolve(cmd, n.filterNames)
	if err != nil {
		return nil, nil, err
	}
	if len(selected) == 0 {
		return nil, nil, goclikit.UsageError(fmt.Errorf("no %s are declared", n.many))
	}
	return selected, cfg, nil
}

// refused is the error a verb that measures returns when it stops before
// measuring anything: exit 3, never 1, because 1 is plan's answer for drift and
// nothing was measured. A usage error keeps its 2.
func refused(err error) error {
	if errors.Is(err, goclikit.ErrUsage) {
		return err
	}
	return &reconcile.ExitError{Code: reconcile.ExitIssue, Err: err}
}

// targets resolves what to walk, with the assets every die may need.
func (n *reconcileNoun) targets(cmd *cobra.Command) ([]reconcile.Target, error) {
	selected, cfg, err := n.selected(cmd)
	if err != nil {
		return nil, refused(err)
	}

	assets, err := loadAssets()
	if err != nil {
		return nil, refused(err)
	}

	walked := make([]reconcile.Target, 0, len(selected))
	for _, target := range selected {
		walked = append(walked, reconcile.Target{Repo: target, Assets: assets, Config: cfg, Memo: &reconcile.Memo{}})
	}
	return walked, nil
}

func (n *reconcileNoun) runReconcile(cmd *cobra.Command, args []string, lens reconcile.Lens) error {
	chosen, err := selectedDies(args)
	if err != nil {
		return err
	}
	walked, err := n.targets(cmd)
	if err != nil {
		return err
	}

	_, results := n.walk(cmd, walked, chosen, lens)

	if n.asJSON {
		if err := reconcile.EmitJSON(cmd.OutOrStdout(), results); err != nil {
			return err
		}
		recordReconcileRun(cmd, chosen, results)
		return reconcile.ExitFor(results)
	}

	reconcile.RenderSummary(cmd.OutOrStdout(), results, n.coverage(results))
	n.renderLeftOut(cmd, args, lens, results)
	recordReconcileRun(cmd, chosen, results)
	return reconcile.ExitFor(results)
}

// renderLeftOut names on stderr what the rows did not show, each beside the
// command that shows it: the converged rows, and what the other verb reports.
func (n *reconcileNoun) renderLeftOut(cmd *cobra.Command, args []string, lens reconcile.Lens,
	results []reconcile.Result,
) {
	var converged, elsewhere int
	for _, r := range results {
		if r.Status == reconcile.Converged {
			converged++
		}
		if (lens == reconcile.LensCheck && r.Pending > 0) || (lens == reconcile.LensPlan && r.Attention > 0) {
			elsewhere++
		}
	}

	w := cmd.ErrOrStderr()
	switch {
	case elsewhere == 0:
	case lens == reconcile.LensCheck:
		row(w, "  %s changes apply would make: %s\n",
			reconcile.Plural(elsewhere, "row has", "rows have"), n.retype(args, "plan"))
	default:
		row(w, "  %s findings apply cannot fix: %s\n",
			reconcile.Plural(elsewhere, "row has", "rows have"), n.retype(args, "check"))
	}
	if converged > 0 && !n.all {
		row(w, "  %s hidden: %s --all\n",
			reconcile.Plural(converged, "converged row", "converged rows"), n.retype(args, cmd.Name()))
	}
}

// retype is the command line a hint names: this run's registry and selection
// under verb.
func (n *reconcileNoun) retype(args []string, verb string) string {
	parts := append([]string{"forge", n.name, verb}, args...)
	if cfgPath != "" {
		parts = append(parts, "-c", cfgPath)
	}
	if len(n.filterNames) > 0 {
		parts = append(parts, "-F", strings.Join(n.filterNames, ","))
	}
	if n.checkouts {
		for _, path := range checkoutPaths {
			parts = append(parts, "--"+checkoutFlag, path)
		}
	}
	return strings.Join(parts, " ")
}

func (n *reconcileNoun) runApply(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	chosen, err := selectedDies(args)
	if err != nil {
		return err
	}
	walked, err := n.targets(cmd)
	if err != nil {
		return err
	}

	// The plan is printed in full before anything is written, and what is acted
	// on is what was printed — Perform re-verifies live rather than the walk
	// taking a second look that may have found something different. A die that
	// reads another die's output is the exception: once that die writes to a
	// repo, the reader is measured there again and acts on what it finds.
	measurements, planned := n.walk(cmd, walked, chosen, reconcile.LensPlan)
	width := reconcile.LabelWidth(walked, chosen)

	if err := n.confirmApply(cmd, args, planned); err != nil {
		return err
	}

	writes := reconcile.AppliedWrites{}
	var results []reconcile.Result
	for i, m := range measurements {
		result := planned[i]
		if again, wrote := writes.Remeasure(ctx, m); wrote != "" {
			m = again
			if remeasured := m.Fold(reconcile.LensPlan); !reflect.DeepEqual(remeasured, result) {
				result = remeasured
				if !n.asJSON {
					render(cmd, result, width)
					row(cmd.ErrOrStderr(), "  %s measured again after %s wrote\n", m.Die.Name(), wrote)
				}
			}
		}
		outcomes := reconcile.Apply(ctx, m)
		writes.Record(m, outcomes)
		if len(outcomes) > 0 {
			result = reconcile.Applied(result, outcomes)
			if !n.asJSON {
				reconcile.RenderResult(cmd.OutOrStdout(), result, width)
			}
			reconcile.RenderOutcomes(cmd.ErrOrStderr(), outcomes, width)
		}
		results = append(results, result)
	}

	if n.asJSON {
		if err := reconcile.EmitJSON(cmd.OutOrStdout(), results); err != nil {
			return err
		}
	} else {
		reconcile.RenderSummary(cmd.OutOrStdout(), results, n.coverage(results))
	}
	recordReconcileRun(cmd, chosen, results)

	// Drift is not a failure of apply — it is what apply just repaired — so only
	// an Issue reaches the exit code here.
	for _, result := range results {
		if result.Status == reconcile.Issue {
			return &reconcile.ExitError{Code: reconcile.ExitIssue}
		}
	}
	return nil
}

// confirmApply gates the unaliased form, where the blast radius is every
// operation forge knows, everywhere.
//
// Naming a die is its own confirmation — the word is the scope — so that form
// keeps running unprompted. cli-design.md scales friction to blast radius, and
// nothing here is destructive in the sense that rule bites on: no die commits,
// so every file-shaped change lands as an unstaged diff. What earns the prompt
// is size, which is why it prints a count rather than a warning.
func (n *reconcileNoun) confirmApply(cmd *cobra.Command, args []string, planned []reconcile.Result) error {
	if len(args) > 0 || n.yes {
		return nil
	}

	pending, targets := pendingSummary(planned)
	if pending == 0 {
		return nil
	}
	scale := fmt.Sprintf("%s across %s",
		reconcile.Plural(pending, "change", "changes"), reconcile.Plural(targets, n.one, n.many))

	// Never block on a closed stdin: a prompt waiting on one deadlocks the
	// caller with no output and no exit code.
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		return goclikit.UsageError(fmt.Errorf("%s pending; pass --yes to apply non-interactively", scale))
	}

	row(cmd.ErrOrStderr(), "\napply %s? [y/N] ", scale)
	answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && answer == "" {
		return err
	}
	if strings.ToLower(strings.TrimSpace(answer)) != "y" {
		// Said out loud rather than exiting silently: a prompt that takes an
		// answer and prints nothing back leaves the operator unsure whether it
		// was read, which is the state a confirmation exists to remove.
		row(cmd.ErrOrStderr(), "canceled — nothing was applied\n")
		return goclikit.ErrReported
	}
	return nil
}

func (n *reconcileNoun) runList(cmd *cobra.Command, _ []string) error {
	selected, cfg, err := n.resolve(cmd, n.filterNames)
	if err != nil {
		return err
	}

	if n.asJSON {
		// An empty selection is a nil slice, which encodes as null.
		if selected == nil {
			selected = []config.Repo{}
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(selected)
	}

	for _, target := range selected {
		row(cmd.OutOrStdout(), "%s\n", target.Name)
	}
	// Under -F or --checkout the set is what was named, so there is nothing to explain.
	if n.scope != nil && len(n.filterNames) == 0 && (!n.checkouts || len(checkoutPaths) == 0) {
		for _, line := range n.scope(cfg.Repos, len(selected)) {
			row(cmd.ErrOrStderr(), "%s\n", line)
		}
	}
	return nil
}

// coverage names what a summary's counts were taken over. Each row is one die
// on one target, so the counts alone read as targets when they are pairs.
func (n *reconcileNoun) coverage(results []reconcile.Result) string {
	targets, dies := map[string]bool{}, map[string]bool{}
	for _, result := range results {
		targets[result.Repo] = true
		dies[result.Die] = true
	}
	return reconcile.Plural(len(dies), "die", "dies") + " on " + reconcile.Plural(len(targets), n.one, n.many)
}

// atMostOneDie constrains the die argument and names both ways out of the
// failure. A verb takes one die name or none, and the two mean different scopes
// rather than one being a degenerate case of the other, so a caller who typed
// several needs to be told which of the two they meant. Counting the arguments
// says neither, and the arity is the one part a caller can already see.
//
// A usage error rather than a plain one: the exit code is what a script reads,
// and 2 is the only failure worth retrying with different arguments.
func atMostOneDie(cmd *cobra.Command, args []string) error {
	if len(args) <= 1 {
		return nil
	}
	return goclikit.UsageError(fmt.Errorf(
		"%s takes one die name or none, received %d: %s\n"+
			"Name one die to run that one, or omit it to run them all — `forge dies list` names them",
		cmd.CommandPath(), len(args), strings.Join(args, ", ")))
}

// selectedDies resolves the die argument, or every die when none was named.
func selectedDies(args []string) ([]reconcile.Die, error) {
	if len(args) == 0 {
		return dies.Builtin(), nil
	}
	die, err := dies.Named(args[0])
	if err != nil {
		return nil, goclikit.UsageError(err)
	}
	return []reconcile.Die{die}, nil
}

// walk measures every target with the chosen dies, one target per CPU at once,
// and folds each measurement through lens. A target's rows print as soon as it
// and every target above it are measured, so a walk over the registry reports
// as it goes rather than all at once at the end.
func (n *reconcileNoun) walk(cmd *cobra.Command, targets []reconcile.Target, chosen []reconcile.Die,
	lens reconcile.Lens,
) ([]reconcile.Measurement, []reconcile.Result) {
	ctx := cmd.Context()
	width := reconcile.LabelWidth(targets, chosen)
	results := make([]reconcile.Result, 0, len(targets)*len(chosen))
	status := newStatusLine(cmd.ErrOrStderr(), len(targets), n.many)

	measurements := reconcile.AssessAll(ctx, targets, chosen, runtime.NumCPU(),
		status.watch(func(measured []reconcile.Measurement) {
			for _, m := range measured {
				result := m.Fold(lens)
				results = append(results, result)
				if !n.asJSON && (n.all || result.Status != reconcile.Converged) {
					render(cmd, result, width)
				}
			}
		}))
	status.clear()
	return measurements, results
}

// render writes one row and the findings beneath it to stdout, and any patch to
// stderr.
func render(cmd *cobra.Command, result reconcile.Result, width int) {
	reconcile.RenderResult(cmd.OutOrStdout(), result, width)
	reconcile.RenderChanges(cmd.OutOrStdout(), cmd.ErrOrStderr(), result, width)
}

// recordReconcileRun files one record per die, so `forge dies stats` keeps
// answering which operations are used even when a walk covered several at once.
//
// A record that cannot be written is named on stderr and leaves the exit code
// alone, because the verb's own work is already done and reported.
func recordReconcileRun(cmd *cobra.Command, chosen []reconcile.Die, results []reconcile.Result) {
	var unrecorded []string
	var cause error
	for _, die := range chosen {
		var mine []reconcile.Result
		for _, result := range results {
			if result.Die == die.Name() {
				mine = append(mine, result)
			}
		}
		if len(mine) == 0 {
			continue
		}
		if err := recordRun(die.Name(), mine); err != nil {
			unrecorded, cause = append(unrecorded, die.Name()), err
		}
	}
	if cause != nil {
		row(cmd.ErrOrStderr(), "not added to the run history (%s): %s\n", strings.Join(unrecorded, ", "), cause)
	}
}

// pendingSummary counts what apply would do, and across how many targets.
func pendingSummary(planned []reconcile.Result) (changes, targets int) {
	seen := map[string]bool{}
	for _, result := range planned {
		changes += result.Pending
		if result.Pending > 0 {
			seen[result.Repo] = true
		}
	}
	return changes, len(seen)
}
