package cmd

import (
	"fmt"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/config"
)

// checkoutFlag names the flag that points a command at a worktree.
const checkoutFlag = "checkout"

// checkoutPaths is each --checkout the running command was given.
var checkoutPaths []string

// addCheckoutFlag declares --checkout on a command that acts on a repo's files.
// The registry names each repo's primary checkout, which other sessions share
// and the commit hook guards, so a session working in a worktree names it here.
// Persistent, so every verb under a namespace takes it, as -c is.
func addCheckoutFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringArrayVar(&checkoutPaths, checkoutFlag, nil,
		"act on the git worktree at `path`, for the registry repo it belongs to, and select that repo (repeatable)")
}

// pointAtCheckouts points each repo that a --checkout belongs to at that
// checkout, and returns those repos' names for the caller to select. Naming a
// checkout selects its repo, so a run given only --checkout acts on that repo
// alone rather than on every active repo at its registry path.
//
// Every path is matched before any entry moves. A moved entry names a worktree,
// and each path is matched against the primary checkout.
func pointAtCheckouts(cmd *cobra.Command, registry *config.SyncerConfig) ([]string, error) {
	var names []string
	given, tops := map[string]string{}, map[string]string{}
	for _, path := range checkoutPaths {
		name, top, err := registry.CheckoutOf(cmd.Context(), path)
		if err != nil {
			return nil, goclikit.UsageError(fmt.Errorf("--checkout %s: %w", path, err))
		}
		if earlier, twice := given[name]; twice {
			return nil, goclikit.UsageError(fmt.Errorf("--checkout names two checkouts of %s: %s and %s", name, earlier, path))
		}
		given[name], tops[name] = path, top
		names = append(names, name)
	}
	for i, repo := range registry.Repos {
		if top, named := tops[repo.Name]; named {
			registry.Repos[i].Path = top
		}
	}
	return names, nil
}
