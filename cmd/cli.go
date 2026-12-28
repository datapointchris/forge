package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/datapointchris/clisurface"
	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/cliaudit"
)

var cliCmd = goclikit.AsNamespace(&cobra.Command{
	Use:   "cli",
	Short: "Read the fleet's command surfaces and compare them",
	Long: `Read what the installed CLIs actually present, and compare it two ways:
against the rest of the fleet, and against what they presented before.

Everything is read from the outside — --help, and cobra's __complete callback
where a tool has one. No bare subcommand is ever run, because the shape most
worth finding is a noun that performs a read when invoked with no verb, and
running it to find out would fire that read.

` + "`audit`" + ` compares tools to each other, and variation there is reported, never
failed. A difference is worth a look rather than a bug. Read the distribution:
one tool differing from ten is drift, while an even split usually marks a
distinction the fleet draws on purpose.

` + "`snapshot`" + ` and ` + "`diff`" + ` compare one tool to its own past. That is the register
that does bind: a command or flag that was there and is not is a broken
contract for whatever called it, which is why it is worth keeping a surface
around to subtract from.`,
	Example: `  # Where the installed CLIs differ from each other
  forge cli audit

  # Record every surface now, then what changed since the last record
  forge cli snapshot
  forge cli diff`,
})

var cliSpecCmd = &cobra.Command{
	Use:   "spec [tool...]",
	Short: "Print the extracted command surface",
	Long: `Print each tool's command tree as it was read.

With no arguments, the tools are the active repos in the registry whose declared
binary is on PATH. A repo declares one as binary in its registry entry, as a
pyproject.toml [project.scripts] key, or as binary: or project_name: in its
goreleaser config. The first of those found on PATH is the one read.

A repo whose declared binary is not on PATH, or printed no help, is listed on
stderr with the step that gets it read, or under unresolved with --json. A repo
that declares none is not listed, because it ships no command.`,
	Example: `  # Each installed CLI's command tree, and which repos' binaries are missing
  forge cli spec

  # One tool's tree, for a script
  forge cli spec forge --json`,
	RunE: runCLISpec,
}

var cliAuditCmd = &cobra.Command{
	Use:   "audit [tool...]",
	Short: "Report where command grammar varies across the fleet",
	Long: `Compare the extracted surfaces and report the variations.

Four things are reported. Verb spellings, as a distribution per job, so the
shape of the split is visible. Bare nouns that act when run with no verb.
Hyphenated verb-noun commands, which read as a namespace that was never
created. And commands whose help carries no example, the root included. Some
commands need none, so each is one to read rather than one to fix.

Exits 0 whatever it finds.`,
	Example: `  # Where verb spellings, bare nouns and missing examples vary across the CLIs
  forge cli audit

  # The same variations, for a script
  forge cli audit --json

  # What one tool does differently, before changing its commands
  forge cli audit forge`,
	RunE: runCLIAudit,
}

var cliSnapshotCmd = &cobra.Command{
	Use:   "snapshot [tool...]",
	Short: "Save the current command surface as the next version",
	Long: `Read the surfaces and keep them, so a later reading can be subtracted.

Saved under forge's own data directory as an incrementing integer — the number
is what gets typed at ` + "`forge cli diff`" + `. Nothing is pruned; a surface is a few
hundred kilobytes and the whole value is having the old one.

Take one before a change that touches a command or a flag, and diff after.`,
	Example: `  # Keep today's surfaces before changing a command or a flag
  forge cli snapshot

  # The same, printing the saved snapshot for a script
  forge cli snapshot --json`,
	RunE: runCLISnapshot,
}

var cliDiffCmd = &cobra.Command{
	Use:   "diff [from] [to]",
	Short: "Report what changed between two command surfaces",
	Long: `Subtract one surface from another and report the commands and flags that
moved.

Each argument is a saved version number or a path to a surface file. With one
argument, it is compared against the installed tools as they are now; with none,
the newest saved version is. So the common form is a bare ` + "`forge cli diff`" + `.

Tools present on only one side are reported whole rather than as every command
they carry — a tool that was not installed when the snapshot was taken would
otherwise bury the renamed flag this exists to surface.

Exits 0 whatever it finds. A removed command is a fact, not a verdict: whether
it broke anything depends on whether something called it.`,
	Args: cobra.MaximumNArgs(2),
	Example: `  # What the installed CLIs changed since the newest snapshot
  forge cli diff

  # What changed between two saved snapshots
  forge cli diff 3 4

  # The installed CLIs against a saved surface file, for a script
  forge cli diff surface.json --json`,
	RunE: runCLIDiff,
}

var cliJSON bool

func init() {
	cliSpecCmd.Flags().BoolVar(&cliJSON, "json", false, "Output as JSON to stdout")
	cliAuditCmd.Flags().BoolVar(&cliJSON, "json", false, "Output as JSON to stdout")
	cliSnapshotCmd.Flags().BoolVar(&cliJSON, "json", false, "Output as JSON to stdout")
	cliDiffCmd.Flags().BoolVar(&cliJSON, "json", false, "Output as JSON to stdout")
	// Every verb here discovers its tools from the registry when no tool is
	// named, which is the common form of all four.
	addRegistryFlag(cliCmd)
	cliCmd.AddCommand(cliSpecCmd, cliAuditCmd, cliSnapshotCmd, cliDiffCmd)
	rootCmd.AddCommand(cliCmd)
}

func runCLISnapshot(cmd *cobra.Command, args []string) error {
	tools, unresolved, err := resolveTools(cmd, args, clisurface.Options{})
	if err != nil {
		return err
	}
	dir, err := cliaudit.SnapshotDir()
	if err != nil {
		return err
	}
	snap, err := clisurface.Save(dir, tools, time.Now())
	if err != nil {
		return err
	}

	if cliJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(snap)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "v%d  %d tools\n", snap.Version, len(snap.Tools)); err != nil {
		return err
	}
	// A snapshot holds surfaces only, so a repo with no binary is reported here
	// rather than written into it where nothing ever read it back.
	for _, u := range unresolved {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), u.Diagnosis())
	}
	return nil
}

// resolveSurface turns one diff argument into a surface. An empty argument means
// read the installed tools now, which is what makes a one-sided diff the useful
// default.
func resolveSurface(cmd *cobra.Command, arg string) (*clisurface.Snapshot, error) {
	if arg == "" {
		tools, _, err := resolveTools(cmd, nil, clisurface.Options{})
		if err != nil {
			return nil, err
		}
		return &clisurface.Snapshot{Tools: tools}, nil
	}
	if version, err := strconv.Atoi(arg); err == nil {
		dir, versions, err := savedVersions()
		if err != nil {
			return nil, err
		}
		if !slices.Contains(versions, version) {
			return nil, goclikit.UsageError(fmt.Errorf("no saved version %d; saved: %s", version, datedVersions(dir, versions)))
		}
		return clisurface.Load(dir, version)
	}
	return clisurface.LoadFile(arg)
}

// savedVersions is the snapshot directory and the versions in it, oldest first.
// It refuses an empty one, since a diff by version has nothing to read there.
func savedVersions() (dir string, versions []int, err error) {
	if dir, err = cliaudit.SnapshotDir(); err != nil {
		return "", nil, err
	}
	if versions, err = clisurface.Versions(dir); err != nil {
		return "", nil, err
	}
	if len(versions) == 0 {
		return "", nil, goclikit.UsageError(errors.New("no saved surface to compare against: run `forge cli snapshot` first"))
	}
	return dir, versions, nil
}

// datedVersions lists each version as it is typed, beside the day it was taken,
// which is what tells two of them apart. One that does not load keeps its
// number alone, because it is not the version that was asked for.
func datedVersions(dir string, versions []int) string {
	listed := make([]string, len(versions))
	for i, version := range versions {
		listed[i] = strconv.Itoa(version)
		if snap, err := clisurface.Load(dir, version); err == nil {
			listed[i] += " (" + snap.Taken.Format(time.DateOnly) + ")"
		}
	}
	return strings.Join(listed, ", ")
}

func runCLIDiff(cmd *cobra.Command, args []string) error {
	from, to := "", ""
	switch len(args) {
	case 1:
		from = args[0]
	case 2:
		from, to = args[0], args[1]
	}

	if from == "" {
		_, versions, err := savedVersions()
		if err != nil {
			return err
		}
		from = strconv.Itoa(versions[len(versions)-1])
	}

	before, err := resolveSurface(cmd, from)
	if err != nil {
		return err
	}
	after, err := resolveSurface(cmd, to)
	if err != nil {
		return err
	}
	d := clisurface.Compare(before, after)

	if cliJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(d)
	}
	return clisurface.WriteDiff(cmd.OutOrStdout(), d)
}

// resolveTools turns the positional arguments into extracted trees, read under
// opts, falling back to registry discovery when none are named.
func resolveTools(cmd *cobra.Command, args []string, opts clisurface.Options) ([]*clisurface.Tool, []cliaudit.Unresolved, error) {
	if len(args) > 0 {
		tools := make([]*clisurface.Tool, 0, len(args))
		for _, name := range args {
			// A named tool that cannot be read is the answer to what was asked,
			// so this fails rather than reporting an empty surface for it.
			tool, err := clisurface.Extract(name, opts)
			if err != nil {
				return nil, nil, err
			}
			tools = append(tools, tool)
		}
		return tools, nil, nil
	}

	cfg, err := loadRepos(cmd)
	if err != nil {
		return nil, nil, err
	}
	found, unresolved := cliaudit.Discover(cfg.Repos)
	tools := make([]*clisurface.Tool, 0, len(found))
	for _, c := range found {
		tool, err := clisurface.Extract(c.Binary, opts)
		if err != nil {
			// Discovery saw the binary on PATH, so failing to read it now is a
			// gap in this run rather than a reason to abandon the sweep.
			unresolved = append(unresolved, cliaudit.Unresolved{Repo: c.Repo, Tried: []string{c.Binary}, Unreadable: true})
			continue
		}
		tools = append(tools, tool)
	}
	return tools, unresolved, nil
}

func runCLISpec(cmd *cobra.Command, args []string) error {
	tools, unresolved, err := resolveTools(cmd, args, clisurface.Options{})
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()

	if cliJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"tools": tools, "unresolved": unresolved})
	}

	if err := cliaudit.WriteSpec(out, tools); err != nil {
		return err
	}
	// A repo whose binary was not found is a diagnostic, not data — it belongs
	// on stderr so `forge cli spec | ...` stays parseable.
	for _, u := range unresolved {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), u.Diagnosis())
	}
	return nil
}

func runCLIAudit(cmd *cobra.Command, args []string) error {
	// Every node's screen is read during the walk anyway, so keeping it costs
	// no spawn, and the examples finding reads it.
	tools, unresolved, err := resolveTools(cmd, args, clisurface.Options{WithBody: true})
	if err != nil {
		return err
	}
	rep := cliaudit.Analyze(tools, unresolved)

	if cliJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return cliaudit.WriteText(cmd.OutOrStdout(), rep)
}
