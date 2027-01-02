package cmd

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/suites"
)

var testCmd = &cobra.Command{
	Use:   "test [repo...]",
	Short: "Run each repo's declared components' test suites",
	Long: `Run the tests of every component the registry declares for a repo.

The command per stack is the one ci/blocks/ generates into that repo's own
workflow, so a local run and CI cannot disagree about what "the tests" means.
A vue or node component runs its package.json's test:unit script where it
has one and test otherwise, as its CI job does.

Four outcomes, not two. ` + "`no_suite`" + ` is a repo with no tests yet, which is not a
failing repo, and pytest's exit 5 lands here. A repo that declares no component
with a suite gets one ` + "`no_suite`" + ` row.

` + "`unknown`" + ` is a component that could not be measured at all — a missing runner,
absent node_modules, a timeout.
Nothing is installed to fix that: it is a fact about this machine rather than
about the code, and repairing it is the machine's configuration manager's job.

Exit 1 if anything failed. ` + "`unknown`" + ` does not fail the run: an unmeasurable
item is not drift and must not move an exit code, or a machine missing one runner
reports a screen of failures.`,
	Example: `  # Every active repo's suites, before a change that reaches them all lands
  forge test

  # One repo's suites, as its CI runs them
  forge test forge

  # Every outcome, for a script
  forge test --json`,
	RunE: runTest,
}

var (
	testJSON       bool
	testFailedOnly bool
	testJobs       int
)

func init() {
	testCmd.Flags().BoolVar(&testJSON, "json", false, "output as JSON to stdout")
	testCmd.Flags().BoolVar(&testFailedOnly, "failed", false, "print the output of each failing suite")
	testCmd.Flags().IntVarP(&testJobs, "jobs", "j", 0, "Repos to test at once; 0 is half the CPUs")
	addRegistryFlag(testCmd)
	addCheckoutFlag(testCmd)
	rootCmd.AddCommand(testCmd)
}

func runTest(cmd *cobra.Command, args []string) error {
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

	started := time.Now()
	results := suites.RunRepos(selected, testJobs)
	elapsed := time.Since(started).Round(time.Millisecond).Seconds()

	if testJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if results == nil {
			results = []suites.Result{}
		}
		if err := enc.Encode(results); err != nil {
			return err
		}
	} else {
		writeResults(cmd, results, elapsed)
	}

	return verdict(results)
}

// verdict is the run's answer, reached the same way whichever form it was
// rendered in.
//
// Its own function because the two render paths returning separately is what
// broke: `--json` exited 0 on a failing suite while the text form exited 1. The
// exit code is the API a caller branches on, so it got the opposite answer
// depending on a formatting flag, and a caller recorded that wrong answer.
//
// ErrReported rather than a message: the failing rows are already printed, and a
// second line would report the same failure twice.
func verdict(results []suites.Result) error {
	for _, result := range results {
		if result.Outcome == suites.Failed {
			return goclikit.ErrReported
		}
	}
	return nil
}

func writeResults(cmd *cobra.Command, results []suites.Result, elapsed float64) {
	out := cmd.OutOrStdout()
	counts := map[suites.Outcome]int{}
	var seconds float64

	for _, result := range results {
		counts[result.Outcome]++
		seconds += result.Seconds

		where := result.Repo
		if result.Dir != "" && result.Dir != "." {
			where += "/" + result.Dir
		}
		note := result.Note
		if note != "" {
			note = "  " + note
		}
		_, _ = fmt.Fprintf(out, "%-9s %-28s %-7s %6.1fs%s\n", result.Outcome, where, result.Stack, result.Seconds, note)
	}

	// Both numbers, because repos run concurrently and the sum alone would read
	// as the run having taken far longer than it did.
	_, _ = fmt.Fprintf(out, "\n%d passed  %d failed  %d unknown  %d no suite   %.1fs elapsed, %.1fs of suite time\n",
		counts[suites.Passed], counts[suites.Failed], counts[suites.Unknown], counts[suites.NoSuite], elapsed, seconds)

	if !testFailedOnly {
		// Only a suite that printed something has output for --failed to show.
		var suitesWithOutput int
		var failing []string
		for _, result := range results {
			if result.Outcome == suites.Failed && result.Output != "" {
				suitesWithOutput++
				failing = append(failing, result.Repo)
			}
		}
		if suitesWithOutput > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s failed: %s prints their output\n",
				reconcile.Plural(suitesWithOutput, "suite", "suites"), rerunFailed(slices.Compact(failing)))
		}
		return
	}
	for _, result := range results {
		if result.Outcome != suites.Failed || result.Output == "" {
			continue
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "\n─── %s %s ───\n%s\n", result.Repo, result.Dir, result.Output)
	}
}

// rerunFailed is the command that runs the named repos' suites again with
// --failed, under this run's registry and checkouts.
func rerunFailed(names []string) string {
	parts := append([]string{"forge", "test"}, names...)
	if cfgPath != "" {
		parts = append(parts, "-c", cfgPath)
	}
	for _, path := range checkoutPaths {
		parts = append(parts, "--"+checkoutFlag, path)
	}
	return strings.Join(append(parts, "--failed"), " ")
}
