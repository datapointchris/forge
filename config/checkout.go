package config

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/datapointchris/forge/gitenv"
)

// CheckoutOf names the registry entry that the checkout at path belongs to, and
// returns the checkout's top directory.
//
// The registry names each repo's primary checkout. A session that works in a
// linked worktree names the worktree, so forge writes where that session
// commits. A checkout belongs to the entry whose path is its main worktree, as
// git lists it, so any worktree of a registry repo answers for that repo. A
// clone made outside every registry path, such as a queued worker's, belongs
// to the entry whose owner and name its origin remote names on GitHub.
func (c *SyncerConfig) CheckoutOf(ctx context.Context, path string) (name, top string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	top, err = gitIn(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", fmt.Errorf("not inside a git checkout: %w", err)
	}
	listing, err := gitIn(ctx, top, "worktree", "list", "--porcelain")
	if err != nil {
		return "", "", fmt.Errorf("listing the worktrees of %s: %w", top, err)
	}
	// git lists the main worktree first.
	first, _, _ := strings.Cut(listing, "\n")
	main, ok := strings.CutPrefix(first, "worktree ")
	if !ok {
		return "", "", fmt.Errorf("git listed no main worktree for %s", top)
	}
	for _, repo := range c.Repos {
		if samePath(repo.Path, main) {
			return repo.Name, top, nil
		}
	}
	if name, ok := c.entryAtOrigin(ctx, top); ok {
		return name, top, nil
	}
	return "", "", fmt.Errorf("a checkout of %s, which no registry entry names by its path or its origin", main)
}

// entryAtOrigin names the entry whose owner and name the checkout's origin
// remote points at on GitHub.
func (c *SyncerConfig) entryAtOrigin(ctx context.Context, top string) (string, bool) {
	remote, err := gitIn(ctx, top, "remote", "get-url", "origin")
	if err != nil {
		return "", false
	}
	owner, name, ok := githubOwnerAndName(remote)
	if !ok {
		return "", false
	}
	for _, repo := range c.Repos {
		if strings.EqualFold(repo.Owner, owner) && strings.EqualFold(repo.Name, name) {
			return repo.Name, true
		}
	}
	return "", false
}

// githubOwnerAndName reads the owner and name from a GitHub remote, written as
// an https or ssh URL or in scp's `git@github.com:owner/name` form. Credentials
// in an https URL are ignored.
func githubOwnerAndName(remote string) (owner, name string, ok bool) {
	var repoPath string
	if after, found := strings.CutPrefix(remote, "git@github.com:"); found {
		repoPath = after
	} else if parsed, err := url.Parse(remote); err == nil && strings.EqualFold(parsed.Hostname(), "github.com") {
		repoPath = parsed.Path
	} else {
		return "", "", false
	}
	repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	owner, name, ok = strings.Cut(repoPath, "/")
	return owner, name, ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// gitIn runs git in dir with the variables that aim it elsewhere removed,
// because forge also runs inside pre-commit hooks, which set GIT_DIR.
func gitIn(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if reason := strings.TrimSpace(stderr.String()); reason != "" {
			return "", fmt.Errorf("%s", reason)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// samePath compares two paths after resolving symlinks, because git prints the
// resolved path and a registry entry may name one through a link.
func samePath(a, b string) bool {
	return resolvedPath(a) == resolvedPath(b)
}

func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
