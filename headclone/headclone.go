// Package headclone makes a throwaway checkout of a repo's HEAD under forge's
// cache, for a command that has to run a tool which rewrites what it reads.
//
// A checkout is where someone may be working, so a command that only wants to
// see what a tool would do runs the tool here instead. The clone borrows the
// repo's objects with --shared and writes nothing into the repo's own .git: a
// worktree would register itself there, and a run killed before it cleaned up
// would leave the entry behind.
package headclone

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/gitenv"
)

// Clone is one throwaway checkout. Remove deletes it.
type Clone struct{ Dir string }

// waitDelay is how long a stopped git may hold its pipes open.
const waitDelay = 5 * time.Second

// Make clones root's HEAD into a fresh directory under forge's cache, in a
// subdirectory named for the command that uses it, and checks HEAD out there
// detached.
func Make(ctx context.Context, root, purpose, name string) (Clone, error) {
	head, err := Git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return Clone{}, err
	}
	parent := filepath.Join(config.CacheHome(), purpose)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return Clone{}, err
	}
	dir, err := os.MkdirTemp(parent, name+"-")
	if err != nil {
		return Clone{}, err
	}
	made := Clone{Dir: dir}
	if _, err := Git(ctx, parent, "clone", "--quiet", "--shared", "--no-checkout", root, dir); err != nil {
		made.Remove()
		return Clone{}, err
	}
	if _, err := Git(ctx, dir, "checkout", "--quiet", "--detach", strings.TrimSpace(head)); err != nil {
		made.Remove()
		return Clone{}, err
	}
	return made, nil
}

// Remove deletes the clone. A link inside it goes as a link, and what it points
// at stays.
func (c Clone) Remove() {
	_ = os.RemoveAll(c.Dir)
}

// Git runs git in dir with stdout returned and stderr folded into the error.
// The variables that aim git at another repository are dropped, because forge
// run from inside a hook inherits them.
func Git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
	cmd.WaitDelay = waitDelay
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", errors.New("git " + strings.Join(args, " ") + ": " + ctx.Err().Error())
		}
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return "", errors.New("git " + strings.Join(args, " ") + ": " + detail)
	}
	return string(out), nil
}
