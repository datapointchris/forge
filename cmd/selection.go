package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/gotermstyle"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/runner"
)

// selectRepos is runner.SelectRepos with a name that matches nothing refused.
// It takes everything declared, because a name reaches a dormant repo and the
// active portfolio is only what no name selects. many is what the entries are
// called: repos, or directories.
func selectRepos(many string, declared []config.Repo, names []string) ([]config.Repo, error) {
	selected := runner.SelectRepos(declared, names)
	missing := unmatched(selected, names)
	if len(missing) == 0 {
		return selected, nil
	}

	refusal := &unmatchedNamesError{Many: many, Missing: missing}
	for _, repo := range runner.AddressableRepos(declared) {
		refusal.Valid = append(refusal.Valid, repo.Name)
	}
	for _, repo := range declared {
		if repo.Status == "retired" && slices.Contains(missing, repo.Name) {
			refusal.Retired = append(refusal.Retired, repo.Name)
		}
	}
	// A usage error rather than a runtime one: naming something that does not
	// exist is the one failure worth retrying with different arguments, and it
	// is almost always a typo or a shell that did not split the list.
	return nil, goclikit.UsageError(refusal)
}

// unmatched is each name no selected entry carries. A run that drops one
// reports the rest, and a caller reads the dropped name as having passed.
func unmatched(selected []config.Repo, names []string) []string {
	found := make(map[string]bool, len(selected))
	for _, repo := range selected {
		found[repo.Name] = true
	}
	var missing []string
	for _, name := range names {
		if name = strings.TrimSpace(name); !found[name] {
			missing = append(missing, name)
		}
	}
	return missing
}

// unmatchedNamesError refuses names that select nothing. It carries the names
// that would, because the reader is stuck on which word to type.
type unmatchedNamesError struct {
	Many    string
	Missing []string
	// Retired are the missing names that are declared and out of reach, where
	// saying only that nothing matched would read as a typo.
	Retired []string
	Valid   []string
}

func (e *unmatchedNamesError) Error() string {
	message := fmt.Sprintf("no %s matched: %s", e.Many, strings.Join(e.Missing, ", "))
	if len(e.Retired) > 0 {
		message += "\nretired, so no verb reaches it: " + strings.Join(e.Retired, ", ")
	}
	if len(e.Valid) == 0 {
		return message + fmt.Sprintf("\nno %s are declared", e.Many)
	}
	return message + fmt.Sprintf("\nthe %s are:\n", e.Many) + wrapList(e.Valid, "  ", gotermstyle.Columns())
}
