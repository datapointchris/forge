package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/datapointchris/goclikit"
	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/dies"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/goclikit/timewindow"
)

var (
	diesListJSON   bool
	diesShowJSON   bool
	diesSearchJSON bool
	diesStatsSince string
	diesStatsUntil string
	diesStatsJSON  bool
)

// diesCmd is the library, and it executes nothing.
//
// Scope is structural: `forge dies` answers what exists, `forge repos` acts on
// repos. So running a die is `forge repos apply <die>`: a die is what gets
// applied, not what does the applying.
var diesCmd = goclikit.AsNamespace(&cobra.Command{
	Use:   "dies",
	Short: "Browse the reusable repo operations",
	Long: `Browse the dies — the reusable operations forge applies to repos.

This is the library. To run one, use a reconcile verb, which takes a die name:

  forge repos plan <die>     what apply would change
  forge repos check <die>    what is wrong that apply cannot fix
  forge repos apply <die>    make it so`,
	Example: `  # Every die, with how often each has run
  forge dies list

  # What one die does, before applying it
  forge dies show precommit`,
})

var diesListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the dies",
	Example: `  # Every die forge can apply, with its run count and last run
  forge dies list

  # The same, for a script
  forge dies list --json`,
	Args: cobra.NoArgs,
	RunE: runDiesList,
}

var diesShowCmd = &cobra.Command{
	Use:   "show <die>",
	Short: "Show one die in full",
	Example: `  # What the pre-commit die does and how often it has run
  forge dies show precommit

  # The same, for a script
  forge dies show precommit --json`,
	Args:              cobra.ExactArgs(1),
	ValidArgsFunction: completeDieNames,
	RunE:              runDiesShow,
}

var diesSearchCmd = &cobra.Command{
	Use:   "search <query>",
	Short: "Search dies by name, description, or tags",
	Example: `  # The dies that check a repo's git hygiene
  forge dies search hygiene

  # The same, for a script; no match prints an empty list
  forge dies search hygiene --json`,
	Args: cobra.ExactArgs(1),
	RunE: runDiesSearch,
}

var diesStatsCmd = &cobra.Command{
	Use:   "stats [die]",
	Short: "Show execution history",
	Example: `  # How often each die has run, and how the last runs went
  forge dies stats

  # Every run of one die over the last week
  forge dies stats precommit --since 7d

  # The same summary, for a script
  forge dies stats --json`,
	Args:              cobra.MaximumNArgs(1),
	ValidArgsFunction: completeDieNames,
	RunE:              runDiesStats,
}

func init() {
	diesListCmd.Flags().BoolVar(&diesListJSON, "json", false, "output as JSON to stdout")
	diesShowCmd.Flags().BoolVar(&diesShowJSON, "json", false, "output as JSON to stdout")
	diesSearchCmd.Flags().BoolVar(&diesSearchJSON, "json", false, "output as JSON to stdout")
	diesStatsCmd.Flags().StringVar(&diesStatsSince, "since", "",
		"only runs at or after then: a span back from now (30m, 12h, 7d, 2w), a day (2026-10-01) or an RFC 3339 instant")
	diesStatsCmd.Flags().StringVar(&diesStatsUntil, "until", "",
		"only runs before then, in the same forms; a day includes all of it")
	diesStatsCmd.Flags().BoolVar(&diesStatsJSON, "json", false, "output as JSON to stdout")

	diesCmd.AddCommand(diesListCmd, diesShowCmd, diesSearchCmd, diesStatsCmd)
	rootCmd.AddCommand(diesCmd)
}

func completeDieNames(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return dies.BuiltinNames(), cobra.ShellCompDirectiveNoFileComp
}

// dieJSON is one die as list, show and search print it for a caller. LastRun is
// null for a die that has never run.
type dieJSON struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Tags        []string   `json:"tags"`
	Runs        int        `json:"runs"`
	LastRun     *time.Time `json:"last_run"`
}

// diesAsJSON pairs each die with its run history. An unreadable history is an
// error here, because a count of zero would say the die has never run.
func diesAsJSON(cmd *cobra.Command, selected []reconcile.Die) ([]dieJSON, error) {
	summaries, err := dieSummaries(cmd)
	if err != nil {
		return nil, err
	}

	entries := make([]dieJSON, 0, len(selected))
	for _, die := range selected {
		entry := dieJSON{Name: die.Name(), Description: die.Description(), Tags: die.Tags()}
		if summary, ran := summaries[die.Name()]; ran {
			entry.Runs, entry.LastRun = summary.RunCount, &summary.LastRun
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func emitDiesJSON(cmd *cobra.Command, selected []reconcile.Die) error {
	entries, err := diesAsJSON(cmd, selected)
	if err != nil {
		return err
	}
	return encodeJSON(cmd.OutOrStdout(), entries)
}

func encodeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func runDiesList(cmd *cobra.Command, _ []string) error {
	if diesListJSON {
		return emitDiesJSON(cmd, dies.Builtin())
	}

	summaries, unread := dieSummaries(cmd)
	dim := color.New(color.Faint)

	out := cmd.OutOrStdout()
	row(out, "\n")
	for _, die := range dies.Builtin() {
		printDieRow(out, die)
		if s, ok := summaries[die.Name()]; ok {
			row(out, "  %-20s %s\n", "", dim.Sprintf("runs: %d │ last: %s", s.RunCount, clockTime(s.LastRun)))
		}
	}
	row(out, "\n")
	noteUnreadHistory(cmd, unread)
	return nil
}

func runDiesShow(cmd *cobra.Command, args []string) error {
	die, err := dies.Named(args[0])
	if err != nil {
		return goclikit.UsageError(err)
	}
	if diesShowJSON {
		entries, err := diesAsJSON(cmd, []reconcile.Die{die})
		if err != nil {
			return err
		}
		return encodeJSON(cmd.OutOrStdout(), entries[0])
	}

	out := cmd.OutOrStdout()
	boldCyan := color.New(color.FgHiCyan, color.Bold)
	yellow := color.New(color.FgHiYellow)

	row(out, "\n%s\n", boldCyan.Sprint(die.Name()))
	row(out, "%s\n", color.New(color.FgHiCyan).Sprint(strings.Repeat("─", len(die.Name()))))
	row(out, "  %s %s\n", yellow.Sprint("Description:"), wrapCell(die.Description(), len("  Description: ")))
	row(out, "  %s        %s\n", yellow.Sprint("Tags:"), strings.Join(die.Tags(), ", "))

	summaries, unread := dieSummaries(cmd)
	if s, ok := summaries[die.Name()]; ok {
		row(out, "  %s        %d (last %s)\n", yellow.Sprint("Runs:"), s.RunCount, clockTime(s.LastRun))
	}
	row(out, "\n")
	noteUnreadHistory(cmd, unread)
	return nil
}

func runDiesSearch(cmd *cobra.Command, args []string) error {
	matches := dies.SearchBuiltin(args[0])
	if diesSearchJSON {
		return emitDiesJSON(cmd, matches)
	}

	out := cmd.OutOrStdout()
	if len(matches) == 0 {
		row(cmd.ErrOrStderr(), "no dies match %q; forge dies list shows every die\n", args[0])
		return nil
	}

	for _, die := range matches {
		printDieRow(out, die)
	}
	return nil
}

// printDieRow writes a die's name and, beside it, its description wrapped
// inside its own column.
func printDieRow(w io.Writer, die reconcile.Die) {
	name := fmt.Sprintf("%-20s", die.Name())
	row(w, "  %s %s\n", color.New(color.FgHiCyan).Sprint(name), wrapCell(die.Description(), len("  "+name+" ")))
}

// row writes one console line, discarding the write error: there is nothing a
// caller can do about a failed write to a terminal that has already gone away.
func row(w io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(w, format, a...)
}

// dieSummaries is each die's run count and last run. A die missing from it has
// never run, so a history that cannot be read is an error rather than an empty
// map. Lines of the log that would not parse are named on stderr, because the
// counts leave them out.
func dieSummaries(cmd *cobra.Command) (map[string]dies.DieSummary, error) {
	statsPath, err := dies.StatsPath()
	if err != nil {
		return nil, fmt.Errorf("resolve stats path: %w", err)
	}
	summaries, skipped, err := dies.LoadSummaries(statsPath)
	noteSkippedRuns(cmd, statsPath, skipped)
	return summaries, err
}

// noteSkippedRuns says how many lines of the run log were left out of every
// count because they would not parse, such as half a line from a run cut
// short.
func noteSkippedRuns(cmd *cobra.Command, statsPath string, skipped int) {
	if skipped > 0 {
		row(cmd.ErrOrStderr(), "these counts leave out %s of %s that would not parse\n",
			reconcile.Plural(skipped, "line", "lines"), statsPath)
	}
}

// noteUnreadHistory says that the run counts are missing because the history
// could not be read. The dies themselves are compiled in, so a console listing
// still prints them.
func noteUnreadHistory(cmd *cobra.Command, err error) {
	if err != nil {
		row(cmd.ErrOrStderr(), "run history not read, so no run counts are shown: %s\n", err)
	}
}

// recordRun appends what a reconcile run did, so `dies stats` answers which
// operations are actually used and when each last ran.
//
// The ok/skip/fail field names do not match the verdicts they count —
// Converged, Drift and Issue. Renaming them orphans every record already in the
// JSONL log, which has no migration step.
func recordRun(dieName string, results []reconcile.Result) error {
	statsPath, err := dies.StatsPath()
	if err != nil {
		return fmt.Errorf("resolve stats path: %w", err)
	}

	record := dies.RunRecord{Die: dieName, Timestamp: time.Now().UTC(), Results: map[string]string{}}
	for _, result := range results {
		record.Results[result.Repo] = string(result.Status)
		switch result.Status {
		case reconcile.Converged:
			record.OK++
		case reconcile.Drift:
			record.Skip++
		case reconcile.Issue:
			record.Fail++
		}
	}

	return dies.RecordRun(statsPath, record)
}

func runDiesStats(cmd *cobra.Command, args []string) error {
	statsPath, err := dies.StatsPath()
	if err != nil {
		return fmt.Errorf("resolve stats path: %w", err)
	}

	records, skipped, err := dies.LoadStats(statsPath)
	if err != nil {
		return err
	}
	noteSkippedRuns(cmd, statsPath, skipped)
	// The log outlives a die that was renamed or removed, so its runs stay
	// reachable by the name they ran under. A typo is in neither, and is refused
	// rather than answered with an empty history that reads as a die never run.
	if len(args) == 1 && !slices.ContainsFunc(records, func(r dies.RunRecord) bool { return r.Die == args[0] }) {
		if _, err := dies.Named(args[0]); err != nil {
			return goclikit.UsageError(err)
		}
	}

	bounds, err := timewindow.Parse(diesStatsSince, diesStatsUntil, time.Now())
	if err != nil {
		return goclikit.UsageError(err)
	}
	records = dies.Within(records, bounds)
	window := windowPhrase(bounds)

	if len(args) == 1 {
		records = dies.StatsForDie(records, args[0])
	}

	if len(records) == 0 {
		if diesStatsJSON {
			return emitDiesStatsJSON(cmd, args, nil, nil)
		}
		row(cmd.ErrOrStderr(), "%s\n", emptyHistoryLine(args, window))
		return nil
	}

	dies.SortNewestFirst(records)

	if len(args) == 1 {
		if diesStatsJSON {
			return emitDiesStatsJSON(cmd, args, records, nil)
		}
		printDieRunHistory(cmd.OutOrStdout(), args[0], window, records)
		return nil
	}

	aggregated := dies.AggregateByDie(records)
	if diesStatsJSON {
		return emitDiesStatsJSON(cmd, args, nil, aggregated)
	}
	printDieStatsSummary(cmd.OutOrStdout(), window, aggregated)
	return nil
}

// emptyHistoryLine says that no run matched, and names the command that
// answers next. A window that matched nothing widens by dropping it. A log with
// no runs at all fills when plan records one, as check and apply also do.
func emptyHistoryLine(args []string, window string) string {
	subject, widen, record := "no runs recorded", "forge dies stats", "forge repos plan"
	if len(args) == 1 {
		subject = "no runs recorded for " + args[0]
		widen += " " + args[0]
		record += " " + args[0]
	}
	if window != "" {
		return subject + window + "; " + widen + " shows every run"
	}
	return subject + "; " + record + " records one"
}

// windowPhrase is the clause a heading takes after the die it names: which
// stretch the runs came from, in this box's zone, and nothing for every run.
func windowPhrase(w timewindow.Window) string {
	switch {
	case w.Since.IsZero() && w.Until.IsZero():
		return ""
	case w.Until.IsZero():
		return " since " + clockTime(w.Since)
	case w.Since.IsZero():
		return " before " + clockTime(w.Until)
	}
	return " between " + clockTime(w.Since) + " and " + clockTime(w.Until)
}

// clockTime is how every dies view prints a time: in this box's zone, with
// the zone's abbreviation. The run log stores UTC, so a time printed without
// converting and labeling it reads as a local time hours off.
func clockTime(t time.Time) string {
	return t.Local().Format(clockLayout)
}

const clockLayout = "2006-01-02 15:04 MST"

// clockWidth is the column a clockTime takes in a table. A zone's abbreviation
// runs from three letters, as EST, to a five-character offset, as +0530.
const clockWidth = len("2006-01-02 15:04 +0530")

// emitDiesStatsJSON keeps one schema per view: the per-die argument returns the
// runs themselves, the default returns the aggregate the table shows.
func emitDiesStatsJSON(cmd *cobra.Command, args []string, records []dies.RunRecord, aggregated []dies.DieStats) error {
	if len(args) == 1 {
		if records == nil {
			records = []dies.RunRecord{}
		}
		return encodeJSON(cmd.OutOrStdout(), records)
	}
	if aggregated == nil {
		aggregated = []dies.DieStats{}
	}
	return encodeJSON(cmd.OutOrStdout(), aggregated)
}

func printDieStatsSummary(w io.Writer, window string, aggregated []dies.DieStats) {
	bold := color.New(color.Bold)
	cyan := color.New(color.FgHiCyan)
	dim := color.New(color.Faint)
	green := color.New(color.FgHiGreen)
	yellow := color.New(color.FgHiYellow)
	red := color.New(color.FgHiRed)

	if window != "" {
		row(w, "\nRuns%s\n", window)
	}
	header := fmt.Sprintf("%-50s %5s %-*s %9s %5s %5s", "Die", "Runs", clockWidth, "Last run", "Converged", "Drift", "Issue")
	row(w, "\n%s\n", bold.Sprint(header))
	row(w, "%s\n", dim.Sprint(strings.Repeat("─", len(header))))

	for _, s := range aggregated {
		row(w, "%s %s %-*s %s %s %s\n",
			cyan.Sprintf("%-50s", s.Die),
			bold.Sprintf("%5d", s.Runs),
			clockWidth, clockTime(s.LastRun),
			green.Sprintf("%9d", s.OK),
			yellow.Sprintf("%5d", s.Skip),
			red.Sprintf("%5d", s.Fail))
	}

	row(w, "\n%s\n\n", dim.Sprint("Per-run history: forge dies stats <die>"))
}

func printDieRunHistory(w io.Writer, name, window string, records []dies.RunRecord) {
	bold := color.New(color.Bold)
	cyan := color.New(color.FgHiCyan)
	dim := color.New(color.Faint)
	green := color.New(color.FgHiGreen)
	yellow := color.New(color.FgHiYellow)
	red := color.New(color.FgHiRed)

	row(w, "\n%s\n", cyan.Sprint(name+window))
	header := fmt.Sprintf("%-*s %9s %5s %5s", clockWidth, "Run", "Converged", "Drift", "Issue")
	row(w, "%s\n", bold.Sprint(header))
	row(w, "%s\n", dim.Sprint(strings.Repeat("─", len(header))))

	for _, r := range records {
		row(w, "%-*s %s %s %s\n",
			clockWidth, clockTime(r.Timestamp),
			green.Sprintf("%9d", r.OK),
			yellow.Sprintf("%5d", r.Skip),
			red.Sprintf("%5d", r.Fail))
	}
	row(w, "\n")
}
