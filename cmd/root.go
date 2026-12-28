package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/goselfupdate/autoupdate"
	"github.com/datapointchris/gotermstyle"
	"github.com/datapointchris/gotermstyle/cobrahelp"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/dies"
	"github.com/datapointchris/forge/reconcile"
)

var cfgPath string

// Embedded asset filesystems, set by main before Execute().
var (
	embeddedPreCommit fs.FS
	embeddedCI        fs.FS
)

// SetEmbeddedAssets stores the embedded filesystems for use by subcommands.
func SetEmbeddedAssets(preCommit, ci fs.FS) {
	embeddedPreCommit = preCommit
	embeddedCI = ci
}

// A die is an argument to a reconcile verb, never a command of its own, and
// nothing in a bare list of subcommands says so: `forge precommit`, `forge ci`
// and `forge dies release` all read as plausible. The help names every die
// from dies.BuiltinNames, so the list cannot lag a die being added, and
// TestEveryPrintedCommandExistsAndEveryCommandHasAnExample holds each command
// line it prints to the real tree.
var rootCmd = &cobra.Command{
	Use:   "forge",
	Short: "Reconcile each repo in the registry against the standards",
	Long: "forge reads the repo registry and operates on each repo: reconciling it\n" +
		"against the standards, running a die or an arbitrary command in it, and\n" +
		"testing what it declares it is built from.\n" +
		"\n" +
		"Start with `forge repos plan` for what apply would change, then\n" +
		"`forge repos apply <die>` to make it so. Naming the die is the\n" +
		"confirmation, so that form runs without asking.\n" +
		"\n" +
		"forge acts on the checkout the registry names for each repo. From a git\n" +
		"worktree, pass `--checkout .` so forge writes to that worktree instead.\n" +
		"\n" +
		"`forge repos check` asks a different question from plan. plan lists\n" +
		"drift a die repairs; check lists what only a person can settle, such as\n" +
		"a hand-written pipeline. A repo can be clean on one and not the other.\n" +
		"\n" +
		"A die is the word given to those verbs, never a command of its own: the\n" +
		"pre-commit config is `forge repos plan precommit`, and the workflows are\n" +
		"`forge repos plan ci`. `forge dies show <die>` says what one does. The\n" +
		"dies are:\n" +
		"\n" +
		wrapList(dies.BuiltinNames(), "  ", 78) + "\n" +
		"\n" +
		"A repo's stacks are declared in the registry rather than reached by a\n" +
		"command: `forge test` runs their suites.\n" +
		"\n" +
		"When a plan row names a pinned version, `forge toolchain show` names the\n" +
		"file every generated pin comes from.\n" +
		"\n" +
		"Questions about the portfolio as a whole belong to fleet: `fleet info`\n" +
		"for everything in flight on one page, `fleet stats` for the shape of\n" +
		"the set.\n" +
		"\n" +
		"`forge config show` prints the registry it resolved and which layer\n" +
		"named it.",
	Example: "  # What apply would change in every active repo\n" +
		"  forge repos plan\n" +
		"\n" +
		"  # Make one die's changes in one repo\n" +
		"  forge repos apply precommit -F forge\n" +
		"\n" +
		"  # What only a person can settle, such as a hand-written pipeline\n" +
		"  forge repos check\n" +
		"\n" +
		"  # Which dies there are, and how often each has run\n" +
		"  forge dies list\n" +
		"\n" +
		"  # Where every generated pin comes from\n" +
		"  forge toolchain show",
	// Execute prints the error itself; cobra's own printer would double every line.
	SilenceErrors: true,
	// A command that fails at runtime — no registry entry, an aborting safety
	// check — is not a misuse of its flags, and burying the reason under a usage
	// dump is how the die's output became unreadable.
	SilenceUsage: true,
}

// run drives the command tree through the shared bootstrap and returns its
// error. Separate from Execute, which exits the process, so a test can run a
// whole command line with the version check suppressed and read the error.
func run(config autoupdate.Config) error {
	cobrahelp.Install(rootCmd)
	return goclikit.Execute(context.Background(), rootCmd, config)
}

func Execute() {
	if err := run(autoupdate.Config{Update: updateConfig()}); err != nil {
		os.Exit(exitCode(rootCmd.ErrOrStderr(), err))
	}
}

// exitCode prints what err leaves unsaid to w and answers the process's exit code.
func exitCode(w io.Writer, err error) int {
	// A reconcile verb that printed its rows leaves only the number. Checked
	// before the printer below: `plan` that found drift exits 1 and prints
	// nothing extra, because pending changes are its answer rather than an
	// error. A verb that refused before measuring carries its reason.
	var verdict *reconcile.ExitError
	if errors.As(err, &verdict) {
		if verdict.Err != nil {
			_, _ = fmt.Fprintln(w, verdict.Err)
		}
		return int(verdict.Code)
	}
	// A reported error is already on screen, so printing it here would say
	// it twice. The update command writes its own ✗ line, and a command
	// given none of the arguments it requires prints its help.
	if !errors.Is(err, goclikit.ErrReported) {
		_, _ = fmt.Fprintln(w, err)
	}
	// 2 says the command line was wrong rather than the run, which is the
	// only failure a caller should retry with different arguments.
	if errors.Is(err, goclikit.ErrUsage) {
		return 2
	}
	return 1
}

// wrapList joins words with commas into indented lines no wider than width.
func wrapList(words []string, indent string, width int) string {
	listed := slices.Clone(words)
	for i := range len(listed) - 1 {
		listed[i] += ","
	}
	return wrapWords(listed, indent, width)
}

// wrapCell is text wrapped to the terminal inside the column that starts after
// used others, for a caller that has already printed those on the first line.
func wrapCell(text string, used int) string {
	indent := strings.Repeat(" ", used)
	return strings.TrimPrefix(wrapWords(strings.Fields(text), indent, gotermstyle.Columns()), indent)
}

// wrapWords joins words with spaces into indented lines no wider than width. A
// word wider than its line gets one of its own. Widths count characters, since
// an em dash is one column and three bytes.
func wrapWords(words []string, indent string, width int) string {
	var lines []string
	line := indent
	for _, word := range words {
		switch {
		case line == indent:
			line += word
		case utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) > width:
			lines = append(lines, line)
			line = indent + word
		default:
			line += " " + word
		}
	}
	return strings.Join(append(lines, line), "\n")
}

// registryFlag is the flag a command declares to accept a registry path.
const registryFlag = "config"

// addRegistryFlag declares -c on a command whose subtree opens the repo
// registry, and only on those.
//
// Cobra prints a root persistent flag under "Global Flags" on every subcommand,
// so declaring it once at the top puts it on `forge version` and `forge dies
// list`, neither of which ever opens a registry. A help screen naming a flag
// its command ignores reads as a fact and is wrong, and nothing distinguishes
// it from the flags that work.
//
// Persistent rather than local, because the namespaces that take it are the
// ones every command under them reads it: repos and directories resolve their
// targets from the registry, cli discovers its tools there, and config show
// reports which registry was resolved. `forge test` has no subtree, so its own
// persistent flag is a local one.
func addRegistryFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVarP(&cfgPath, registryFlag, "c", "",
		"path to repos file (overrides forge config)")
}

// loadRepos resolves the repo registry for one command, honoring the -c
// override when set and otherwise reading the path from the forge config (with
// the syncer fallback).
//
// It takes the command so the flag and the read cannot come apart: a command
// that opens the registry without declaring -c would silently ignore a path
// someone typed, and this names it instead. That is the half a list of carriers
// cannot see, since such a command is absent from both sides of the comparison.
//
// A registry it cannot read is a refusal, so each command exits 3 for it. 1 is
// the answer for a failing suite or a pending change, and nothing was measured.
func loadRepos(cmd *cobra.Command) (*config.SyncerConfig, error) {
	// LocalFlags covers a command's own declaration, persistent or not;
	// InheritedFlags covers the namespace form. Together they are what the help
	// screen shows, which is the claim being kept honest.
	if cmd.LocalFlags().Lookup(registryFlag) == nil && cmd.InheritedFlags().Lookup(registryFlag) == nil {
		return nil, fmt.Errorf("%s reads the repo registry without declaring -c, "+
			"so a path passed there would be ignored", cmd.CommandPath())
	}
	load := config.LoadRepos
	if cfgPath != "" {
		load = func() (*config.SyncerConfig, error) { return config.LoadSyncerConfig(cfgPath) }
	}
	registry, err := load()
	if err != nil {
		path, layer := resolveReposPath()
		return nil, refused(unreadableRegistry(path, layer, err))
	}
	return registry, nil
}

// unreadableRegistry says which registry could not be read and what chose it.
// A missing one also names each way to choose another, because on a new machine
// nothing has chosen one yet.
func unreadableRegistry(path, layer string, err error) error {
	// A layer that is a key in forge's config ends in that file's path.
	if key, file, found := strings.Cut(layer, " in "); found {
		layer = key + " in " + tildePath(file)
	}
	where := fmt.Sprintf("%s (chosen by %s)", tildePath(path), layer)

	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no repo registry at %s\n\n"+
			"Set `repos_registry` in forge's config to the file that lists this machine's\n"+
			"repos. Export FORGE_REPOS_REGISTRY or pass -c <path> to name one for a single\n"+
			"run. `forge config show` prints where forge looks and which layer answered", where)
	}
	// The path is already in the sentence, so only the reason is taken from an
	// error that names it too.
	var failedRead *fs.PathError
	if errors.As(err, &failedRead) {
		err = failedRead.Err
	}
	return fmt.Errorf("cannot read the repo registry at %s: %w", where, err)
}

// tildePath is path with the home directory written as ~, as a person types it.
func tildePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if rest, inHome := strings.CutPrefix(path, strings.TrimSuffix(home, "/")+"/"); inHome {
		return "~/" + rest
	}
	return path
}
