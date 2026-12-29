package dies

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/datapointchris/forge/reconcile"
)

// errNotGitHub means the repo is hosted somewhere gh cannot speak to.
//
// Not a failure and not drift. A repo on Bitbucket is not a repo that has
// fallen behind — it is one whose provider has its own settings and its own
// tool, and the remote is the only thing that actually knows which.
var errNotGitHub = errors.New("not a GitHub remote")

// unmeasurable is why a die could not tell, as opposed to what it found.
//
// The distinction matters at fleet scale: one unauthenticated gh would
// otherwise report every repo as drifted, and `apply` would then be offered as
// the fix for a login problem.
type unmeasurable struct{ reason string }

func (u unmeasurable) Error() string { return u.reason }

// unknownChange is the Change an unmeasurable observation produces: counted and
// named, in neither lens, and never in the exit code.
func unknownChange(item, reason string) reconcile.Change {
	return reconcile.Change{
		Item:    item,
		Verdict: reconcile.Unknown,
		Repair:  reconcile.NoRepair,
		Detail:  reason,
	}
}

// anyUnmeasured is whether a die's summary would claim what it never read.
func anyUnmeasured(changes []reconcile.Change) bool {
	return slices.ContainsFunc(changes, func(c reconcile.Change) bool { return c.Verdict == reconcile.Unknown })
}

// ghRepo identifies a repo to the GitHub API.
type ghRepo struct {
	slug          string
	defaultBranch string
}

// resolveGitHubRepo asks gh for the slug rather than parsing the remote URL: gh
// handles ssh, https and the .git suffix, and it is already the thing that has
// to agree with the API.
//
// gh is handed origin's URL. Left to choose, gh ranks a remote named
// `upstream` above `origin`, so a fork would be measured as its parent.
func resolveGitHubRepo(ctx context.Context, dir string) (ghRepo, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return ghRepo{}, unmeasurable{"gh is not installed"}
	}

	remote, err := runIn(ctx, dir, "git", "config", "--get", "remote.origin.url")
	if err != nil || remote == "" {
		return ghRepo{}, errNotGitHub
	}
	if !strings.Contains(remote, "github.com") {
		return ghRepo{}, errNotGitHub
	}

	out, err := runIn(ctx, dir, "gh", "repo", "view", remote, "--json", "nameWithOwner,defaultBranchRef",
		"-q", `"\(.nameWithOwner) \(.defaultBranchRef.name)"`)
	if err != nil {
		return ghRepo{}, unmeasurable{"gh could not identify this repo (check `gh auth status`)"}
	}

	fields := strings.Fields(out)
	if len(fields) == 0 {
		return ghRepo{}, unmeasurable{"gh returned no repo identity"}
	}
	repo := ghRepo{slug: fields[0]}
	if len(fields) > 1 && fields[1] != "null" {
		repo.defaultBranch = fields[1]
	}
	return repo, nil
}

// runIn runs a command in a repo directory and returns its trimmed stdout.
//
// stdout only, and the error carries stderr. gh prints API errors to stdout, so
// a combined capture would fold a 404 body into the value being parsed — the
// bug that made a repo with no branch protection look like it had some.
//
// The error carries stdout where stderr is empty, because some tools, such as
// pre-commit, write their reason for failing there. The value stays stdout's
// alone either way.
func runIn(ctx context.Context, dir, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	if err := runProcess(ctx, dir, nil, &stdout, &stderr, name, args...); err != nil {
		reason := strings.TrimSpace(stderr.String())
		if reason == "" {
			reason = strings.TrimSpace(stdout.String())
		}
		return "", fmt.Errorf("%s: %w: %s", name, err, reason)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// settingChange is one repo setting that is not what the standard wants.
func settingChange(name, observed, want string) reconcile.Change {
	found := observed
	if found == "" {
		found = "unset"
	}
	return reconcile.Change{
		Item:     name,
		Verdict:  reconcile.Stale,
		Repair:   reconcile.Automatic,
		Detail:   fmt.Sprintf("%s is %s; expected %s", name, found, want),
		Observed: observed,
	}
}

// ghRepoKey is the memo key for a target's resolved ghRepo.
type ghRepoKey struct{}

// forgetGitHubRepo drops the target's resolved ghRepo, for a Perform that has
// just changed what GitHub would answer.
func forgetGitHubRepo(t reconcile.Target) {
	t.Memo.Delete(ghRepoKey{})
}

// observeGitHub folds the two non-answers into what each die should report:
// a non-GitHub remote is out of scope and says so, and anything else that
// could not be reached is unmeasured.
//
// A resolved repo is kept on the target's memo, because every GitHub die asks
// the same question of the same remote, and each Perform asks it again. Only an
// answer is kept: a gh that could not reach GitHub is asked again next time.
func observeGitHub(ctx context.Context, t reconcile.Target, item string) (ghRepo, []reconcile.Change, string, error) {
	// A directory with no .git resolves to errNotGitHub anyway, because
	// `git config --get remote.origin.url` exits 1 outside a repo. Saying so
	// here rather than relying on that costs one stat instead of a subprocess,
	// and reports the actual reason rather than a fallback that happens to land
	// in the right place.
	if !t.Versioned() {
		return ghRepo{}, nil, "not a git repo", nil
	}
	if kept, ok := t.Memo.Load(ghRepoKey{}); ok {
		return kept.(ghRepo), nil, "", nil
	}
	repo, err := resolveGitHubRepo(ctx, t.Repo.Path)
	switch {
	case errors.Is(err, errNotGitHub):
		return ghRepo{}, nil, "not a GitHub remote", nil
	case err != nil:
		var cannot unmeasurable
		if errors.As(err, &cannot) {
			return ghRepo{}, []reconcile.Change{unknownChange(item, cannot.reason)}, "", nil
		}
		return ghRepo{}, nil, "", err
	}
	t.Memo.Store(ghRepoKey{}, repo)
	return repo, nil, "", nil
}

// pipeTo runs a command with a body on stdin, for the API calls that take a
// JSON document rather than fields.
func pipeTo(ctx context.Context, dir, body, name string, args ...string) error {
	var stderr bytes.Buffer
	if err := runProcess(ctx, dir, strings.NewReader(body), nil, &stderr, name, args...); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
