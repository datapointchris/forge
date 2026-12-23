package config

import (
	"bytes"
	"context"
	"fmt"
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
// git lists it, so any worktree of a registry repo answers for that repo.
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
	return "", "", fmt.Errorf("a checkout of %s, which no registry entry names", main)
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
