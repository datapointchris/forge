package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/datapointchris/goclikit"
	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/pins"
	"github.com/datapointchris/forge/reconcile"
)

// pinsCmd bumps one pin in one repo to a version somebody chose. It chooses
// none itself: the version is an argument, and the bump only writes it where
// the repo keeps it, with the tool that owns that file.
var pinsCmd = goclikit.AsNamespace(&cobra.Command{
	Use:   "pins",
	Short: "Bump one pin in one repo to a version a person chose",
	Long: `Bump one pin in one repo, to the version given, where the repo keeps it.

  plan    run the bump in a throwaway clone and print its diff
  apply   run the same bump, then write its diff to the checkout

forge chooses no pin; it writes a pin that a person chose. Each kind is
written by the tool that owns its file:

  python:<package>=<version>   uvx uv@<the uv-pre-commit hook's rev> lock --upgrade-package
  npm:<package>=<version>      npm install for a direct dependency; npm update
                               for a transitive one where that lands on the
                               version exactly, and an overrides entry where
                               it does not
  go:<module>=<version>        go get, then go mod tidy
  cargo:<crate>=<version>      cargo update --precise
  image:<name>=<tag>@<digest>  every image: line in a YAML file, and every
                               Dockerfile FROM, naming the image

A copy or a tag already past the version is left alone, so a bump never
moves a pin down. Where a lock or the repo holds several copies, a copy on
another release line is left alone too, apart from an npm copy that a
package.json declares. A tag with no version number in it, such as latest,
takes the version where one site names the image. Where several do, it sits
on no release line, so a numbered version leaves it.

The repo is named, never found from the working directory. Every bump runs
in a throwaway clone of HEAD, so plan writes nothing in the checkout or its
.git, and apply writes every file of the diff or none. A checkout that
already holds the diff has nothing to change. One with uncommitted edits to
a file in the diff is refused.

Nothing in the repo holding the pin is its own outcome, absent, rather than
a refusal: no lock of its kind holds the package, or no file names the image.

Exit codes: 0 nothing to change, absent included, or apply wrote the diff;
1 plan found a diff to write; 2 usage, including an image version without
its digest; 3 refused, with nothing written.`,
	Example: `  # The lock's diff for one package, written nowhere
  forge pins plan life python:pydantic=2.12.5

  # Every site naming the image, at the tag and its digest
  forge pins apply homelab image:postgres=16.15-alpine@sha256:<digest>`,
})

var pinsJSON bool

func newPinsVerb(use, short, example string, write bool) *cobra.Command {
	verb := &cobra.Command{
		Use:     use + " <repo> <kind>:<name>=<version>",
		Short:   short,
		Example: example,
		Args:    cobra.ExactArgs(2),
		RunE:    func(cmd *cobra.Command, args []string) error { return runPins(cmd, args, write) },
	}
	verb.Flags().BoolVar(&pinsJSON, "json", false, "Print the bump's whole result as JSON")
	return verb
}

func init() {
	pinsCmd.AddCommand(
		newPinsVerb("plan", "Run the bump in a throwaway clone and print its diff",
			"  forge pins plan life python:pydantic=2.12.5\n  forge pins plan life npm:vite=7.1.11 --json", false),
		newPinsVerb("apply", "Run the bump, then write its diff to the checkout",
			"  forge pins apply life go:golang.org/x/net=v0.47.0", true),
	)
	addRegistryFlag(pinsCmd)
	addCheckoutFlag(pinsCmd)
	rootCmd.AddCommand(pinsCmd)
}

func runPins(cmd *cobra.Command, args []string, write bool) error {
	pin, err := pins.Parse(args[1])
	if err != nil {
		return goclikit.UsageError(err)
	}
	cfg, err := loadRepos(cmd)
	if err != nil {
		return err
	}
	checkedOut, err := pointAtCheckouts(cmd, cfg)
	if err != nil {
		return err
	}
	for _, name := range checkedOut {
		if name != args[0] {
			return goclikit.UsageError(fmt.Errorf("--checkout names a checkout of %s, and this bump is on %s", name, args[0]))
		}
	}
	selected, err := selectRepos("repos", cfg.Repos, args[:1])
	if err != nil {
		return err
	}
	if len(selected) != 1 {
		return goclikit.UsageError(fmt.Errorf("%d registry entries are named %s, and a bump takes one repo", len(selected), args[0]))
	}

	var opts pins.Options
	if pin.Kind == pins.Python {
		manifest, err := loadVersions()
		if err != nil {
			return refused(err)
		}
		opts.UVVersion, _ = manifest.HookPinnedVersion("uv")
	}

	// A tool leads its own process group, so only this stops it on a Ctrl-C and
	// lets the clone be removed.
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bump := pins.Plan
	if write {
		bump = pins.Apply
	}
	result, err := bump(ctx, selected[0], pin, opts)
	if err != nil {
		return &reconcile.ExitError{Code: reconcile.ExitIssue, Err: err}
	}

	if pinsJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(result); err != nil {
			return err
		}
	} else {
		writePinsResult(cmd.OutOrStdout(), result)
	}
	return pinsVerdict(result)
}

// pinsVerdict is the exit code, whichever form printed the result.
func pinsVerdict(result pins.Result) error {
	switch {
	case result.Outcome == pins.Refused:
		return &reconcile.ExitError{Code: reconcile.ExitIssue}
	case result.Outcome == pins.Changed && !result.Applied:
		return &reconcile.ExitError{Code: reconcile.ExitDrift}
	default:
		return nil
	}
}

func writePinsResult(out io.Writer, result pins.Result) {
	bold, dim := color.New(color.Bold), color.New(color.Faint)
	red, green := color.New(color.FgHiRed), color.New(color.FgHiGreen)

	row(out, "%s  %s\n", bold.Sprint(result.Repo), result.Pin)
	for _, site := range result.Sites {
		where := site.Path
		if site.Line > 0 {
			where = fmt.Sprintf("%s:%d", site.Path, site.Line)
		}
		if site.Before == site.After {
			row(out, "  %s  holds %s\n", where, site.Before)
		} else {
			row(out, "  %s  %s → %s\n", where, site.Before, site.After)
		}
		if site.Left != "" {
			row(out, "    %s\n", dim.Sprint("left: "+site.Left))
		}
	}
	for _, refusal := range result.Refusals {
		where := refusal.Path
		if refusal.Line > 0 {
			where = fmt.Sprintf("%s:%d", refusal.Path, refusal.Line)
		}
		if where != "" {
			where += "  "
		}
		row(out, "  %s %s%s\n", red.Sprint("refused"), where, refusal.Reason)
	}
	for _, command := range result.Commands {
		row(out, "  %s\n", dim.Sprintf("ran in %s: %s", command.Dir, strings.Join(command.Args, " ")))
	}
	if result.Diff != "" {
		row(out, "\n%s\n", strings.TrimRight(result.Diff, "\n"))
	}

	files := strings.Join(result.Files, ", ")
	switch {
	case result.Outcome == pins.Refused:
		row(out, "\nnothing written\n")
	case result.Outcome == pins.Absent:
		row(out, "\nnothing to change: %s\n", pins.AbsentFrom(result))
	case result.Outcome == pins.Unchanged && len(result.Files) > 0:
		row(out, "\nnothing to change: the checkout already holds this diff, uncommitted\n")
	case result.Outcome == pins.Unchanged:
		row(out, "\nnothing to change: every site on the version's release line holds %s or later\n", result.Version)
	case result.Applied:
		row(out, "\n%s %s\n", green.Sprint("wrote"), files)
	default:
		row(out, "\nwould write %s; apply writes it\n", files)
	}
}
