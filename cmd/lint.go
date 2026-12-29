package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sort"
	"syscall"
	"time"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/lint"
	"github.com/datapointchris/forge/reconcile"
)

var lintCmd = &cobra.Command{
	Use:   "lint [repo...]",
	Short: "Run the pre-commit hooks each repo's CI runs, over every file",
	Long: `Run the hooks in each repo's committed .pre-commit-config.yaml that its CI
runs, over every file the repo tracks. That is every hook at the pre-commit
stage, the repo's own custom hooks included.

Three kinds of hook are not run:
  - refcheck, whose verdict depends on what is on this machine.
  - A hook at another stage, such as one that reads the commit message.
  - A hook the config's top-level ci: skip names. That is where a repo names a
    hook needing a workstation, such as one driving an editor or a local stack.
    It also names a hook running a suite that a stack job in CI runs in full.

The repo's generated CI chooses its hooks by the same rule, with one more left
out. In a repo with a Go component, its Go job runs the tests that
go-test-repo-mod would. This command still runs that hook.

CI runs the hooks over what a push changed, and this runs them over every
file, so it can fail where CI passes.

Each repo is linted in a throwaway clone of its HEAD under forge's cache,
because several hooks rewrite what they check. The checkout is never written,
so an uncommitted change is not what gets linted. With --checkout, the HEAD
is that worktree's.

Four outcomes, not two. ` + "`no_hooks`" + ` is a repo with no committed config, or none
of its hooks that CI runs. ` + "`unknown`" + ` is a hook whose tool is not on this machine,
a hook environment pre-commit could not set up, or a repo that ran out of time.
Nothing is installed to fix that: it is a fact about this machine rather than
about the code.

Exit 1 if any hook failed. ` + "`unknown`" + ` does not fail the run, because an
unmeasurable item is not drift.`,
	Example: `  # Whether every active repo passes the hooks its CI runs, over every file
  forge lint

  # One repo, before pushing a change to its hook config
  forge lint forge

  # What each hook that failed or could not run printed, to fix it
  forge lint --failed`,
	RunE: runLint,
}

var (
	lintJSON       bool
	lintFailedOnly bool
	lintJobs       int
)

func init() {
	lintCmd.Flags().BoolVar(&lintJSON, "json", false, "Output as JSON to stdout")
	lintCmd.Flags().BoolVar(&lintFailedOnly, "failed", false, "Print the output of each hook that failed or could not run")
	lintCmd.Flags().IntVarP(&lintJobs, "jobs", "j", 0, "Repos to lint at once; 0 is half the CPUs")
	addRegistryFlag(lintCmd)
	addCheckoutFlag(lintCmd)
	rootCmd.AddCommand(lintCmd)
}

func runLint(cmd *cobra.Command, args []string) error {
	cfg, err := loadRepos(cmd)
	if err != nil {
		return err
	}
	checkedOut, err := pointAtCheckouts(cmd, cfg)
	if err != nil {
		return err
	}
	selected, err := selectRepos("repos", cfg.Repos, slices.Concat(args, checkedOut))
	if err != nil {
		return err
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })

	// Hooks lead their own process groups, so only this stops them on a Ctrl-C.
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	started := time.Now()
	results := lint.RunRepos(ctx, selected, lintJobs)
	elapsed := time.Since(started).Round(time.Millisecond).Seconds()

	if lintJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if results == nil {
			results = []lint.Result{}
		}
		if err := enc.Encode(results); err != nil {
			return err
		}
	} else {
		writeLintResults(cmd, results, elapsed)
	}

	if ctx.Err() != nil {
		return errors.New("interrupted: the rows above are partial")
	}
	return lintVerdict(results)
}

// lintVerdict is the run's answer whichever form it was rendered in, for the
// reason verdict gives.
func lintVerdict(results []lint.Result) error {
	for _, result := range results {
		if result.Outcome == lint.Failed {
			return goclikit.ErrReported
		}
	}
	return nil
}

func writeLintResults(cmd *cobra.Command, results []lint.Result, elapsed float64) {
	out := cmd.OutOrStdout()
	counts := map[lint.Outcome]int{}
	var seconds float64

	for _, result := range results {
		counts[result.Outcome]++
		seconds += result.Seconds
		note := result.Note
		if note != "" {
			note = "  " + note
		}
		_, _ = fmt.Fprintf(out, "%-9s %-28s %6.1fs%s\n", result.Outcome, result.Repo, result.Seconds, note)
	}

	_, _ = fmt.Fprintf(out, "\n%d passed  %d failed  %d unknown  %d no hooks   %.1fs elapsed, %.1fs of lint time\n",
		counts[lint.Passed], counts[lint.Failed], counts[lint.Unknown], counts[lint.NoHooks], elapsed, seconds)

	if !lintFailedOnly {
		var held int
		var repos []string
		for _, result := range results {
			if n := len(heldOutput(result.Hooks)); n > 0 {
				held += n
				repos = append(repos, result.Repo)
			}
		}
		if held > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s failed or could not run: %s prints their output\n",
				reconcile.Plural(held, "hook", "hooks"), rerunFailed("lint", repos))
		}
		return
	}
	for _, result := range results {
		for _, hook := range heldOutput(result.Hooks) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n─── %s %s ───\n%s\n", result.Repo, hook.ID, hook.Output)
		}
	}
}

// heldOutput is each hook that failed or could not run and printed something.
// A hook that could not run printed why, which its row's note leaves out.
func heldOutput(hooks []lint.Hook) []lint.Hook {
	var held []lint.Hook
	for _, hook := range hooks {
		if (hook.Outcome == lint.Failed || hook.Outcome == lint.Unknown) && hook.Output != "" {
			held = append(held, hook)
		}
	}
	return held
}
