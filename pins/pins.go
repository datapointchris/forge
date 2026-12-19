// Package pins bumps one pin in one repo to a version a person chose, where the
// repo keeps it: a lock, a manifest, or an image reference.
//
// forge chooses no pin. The version arrives from whoever runs the bump, and the
// bump writes it with the tool that owns the file, so a lock comes out as that
// tool would write it by hand.
//
// Every bump runs in a throwaway clone of the repo's HEAD. Plan stops there and
// returns the diff. Apply hands the same diff to `git apply` in the checkout,
// which writes every file or none. So plan is a prefix of apply's call graph.
// Both read the checkout first. One that already holds the diff answers
// unchanged. One with uncommitted edits to a file in the diff is refused,
// because the diff was planned from HEAD.
package pins

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/gitenv"
	"github.com/datapointchris/forge/headclone"
)

// Kind names where a pin lives, and so which tool writes it.
type Kind string

const (
	Python Kind = "python"
	Npm    Kind = "npm"
	Go     Kind = "go"
	Cargo  Kind = "cargo"
	Image  Kind = "image"
)

// Kinds lists each kind, in the order help lists them.
var Kinds = []Kind{Python, Npm, Go, Cargo, Image}

// Pin is one `<kind>:<name>=<version>`.
type Pin struct {
	Kind    Kind
	Name    string
	Version string
}

func (p Pin) String() string { return string(p.Kind) + ":" + p.Name + "=" + p.Version }

// ErrSpelling marks a malformed pin. The caller types it again, so it is a
// usage error rather than a refusal.
var ErrSpelling = errors.New("pin spelling")

// Parse reads `<kind>:<name>=<version>`. A Go module's version takes the v its
// go.mod spells, so a version from a scanner that drops it still matches. An
// image version carries its digest, and one without it is a spelling error.
func Parse(spec string) (Pin, error) {
	kind, rest, found := strings.Cut(spec, ":")
	name, version, named := strings.Cut(rest, "=")
	if !found || !named || name == "" || version == "" || strings.ContainsAny(spec, " \t\n") {
		return Pin{}, fmt.Errorf("%w: %q is not <kind>:<name>=<version>", ErrSpelling, spec)
	}
	pin := Pin{Kind: Kind(kind), Name: name, Version: version}
	if !slices.Contains(Kinds, pin.Kind) {
		return Pin{}, fmt.Errorf("%w: %q is no kind a bump knows; the kinds are %s", ErrSpelling, kind, kindList())
	}
	if pin.Kind == Go && !strings.HasPrefix(pin.Version, "v") {
		pin.Version = "v" + pin.Version
	}
	if pin.Kind == Image && !imageVersionRE.MatchString(pin.Version) {
		return Pin{}, fmt.Errorf("%w: an image pin is <tag>@sha256:<digest>, the tag with the index digest it resolved to, and %q is not", ErrSpelling, pin.Version)
	}
	return pin, nil
}

func kindList() string {
	names := make([]string, len(Kinds))
	for i, kind := range Kinds {
		names[i] = string(kind)
	}
	return strings.Join(names, ", ")
}

// Outcome is what one bump turned out to be.
type Outcome string

const (
	// Changed means the bump writes files: plan returns their diff, and apply
	// has written them.
	Changed Outcome = "changed"
	// Unchanged means each site on the version's release line already holds
	// it or a later one, or the checkout already holds the diff uncommitted.
	// Files and Diff are set in the second case.
	Unchanged Outcome = "unchanged"
	// Refused means nothing was written, and Refusals says why.
	Refused Outcome = "refused"
	// Absent means nothing in the repo holds the pin: no lock of its kind holds
	// the package, or no YAML file or Dockerfile names the image. So nothing
	// was written, and nothing needs writing. A caller bumping a lock again
	// after an earlier bump took the package out reads it here, apart from a
	// refusal.
	Absent Outcome = "absent"
)

// Site is one place holding the pin: a lock file, or one line naming an
// image. Before and After are what it held and what it holds once bumped. A
// lock holding several copies of a package lists each, comma-separated.
type Site struct {
	Path   string `json:"path"`
	Line   int    `json:"line,omitempty"`
	Before string `json:"before"`
	After  string `json:"after"`
	// Left names what the bump leaves alone here, and why: a copy or a tag on
	// another release line than the version asked for.
	Left string `json:"left,omitempty"`
}

// Refusal says why nothing was written. Path and Line are set where the
// reason belongs to one site.
type Refusal struct {
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Reason string `json:"reason"`
}

// Command is one tool run, in the directory it ran in, relative to the repo.
type Command struct {
	Dir  string   `json:"dir"`
	Args []string `json:"args"`
}

// Result is one bump's whole account.
type Result struct {
	Repo    string `json:"repo"`
	Pin     string `json:"pin"`
	Kind    Kind   `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// Applied says whether the diff reached the checkout. Plan leaves it false.
	Applied  bool      `json:"applied"`
	Outcome  Outcome   `json:"outcome"`
	Sites    []Site    `json:"sites"`
	Refusals []Refusal `json:"refusals,omitempty"`
	Commands []Command `json:"commands,omitempty"`
	Files    []string  `json:"files,omitempty"`
	Diff     string    `json:"diff,omitempty"`
}

// Options carries what a bump takes from the declaration rather than from the
// pin.
type Options struct {
	// UVVersion is the uv release the uv-pre-commit hook pins. A uv.lock is
	// written by that release and no other, because a lock records the format
	// revision of whichever uv last rewrote it.
	UVVersion string
}

// Timeout bounds one bump, tools included. A lock resolution waits on a
// package index, so only a hung tool reaches it.
const Timeout = 10 * time.Minute

// Plan runs the bump in a throwaway clone and returns its diff. Nothing in the
// repo's tree or its .git is written.
func Plan(ctx context.Context, repo config.Repo, pin Pin, opts Options) (Result, error) {
	return bump(ctx, repo, pin, opts, false)
}

// Apply runs Plan, then writes its diff to the checkout with `git apply`.
func Apply(ctx context.Context, repo config.Repo, pin Pin, opts Options) (Result, error) {
	return bump(ctx, repo, pin, opts, true)
}

// locks maps each kind kept in a lock to that lock's stack.
var locks = map[Kind]lockStack{
	Python: pythonLock,
	Npm:    npmLock,
	Go:     goModule,
	Cargo:  cargoLock,
}

// stacks maps each kind to the bump that finds its sites and writes them.
var stacks = map[Kind]func(*workspace) error{
	Python: bumpLocks(locks[Python]),
	Npm:    bumpLocks(locks[Npm]),
	Go:     bumpLocks(locks[Go]),
	Cargo:  bumpLocks(locks[Cargo]),
	Image:  bumpImage,
}

// LockKind is the kind whose bump writes the lock at file, a path at any depth, such as
// web/package-lock.json. ok is false for a file that no bump writes, such as poetry.lock.
func LockKind(file string) (kind Kind, ok bool) {
	for kind, stack := range locks {
		if path.Base(file) == stack.file {
			return kind, true
		}
	}
	return "", false
}

func bump(parent context.Context, repo config.Repo, pin Pin, opts Options, write bool) (Result, error) {
	result := Result{Repo: repo.Name, Pin: pin.String(), Kind: pin.Kind, Name: pin.Name, Version: pin.Version, Sites: []Site{}}
	root, err := config.ExpandTilde(repo.Path)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(parent, Timeout)
	defer cancel()
	clone, err := headclone.Make(ctx, root, "pins", repo.Name)
	if err != nil {
		return result, err
	}
	defer clone.Remove()

	cloned := repo
	cloned.Path = clone.Dir
	w := &workspace{ctx: ctx, dir: clone.Dir, repo: cloned, pin: pin, opts: opts, result: &result}
	if err := stacks[pin.Kind](w); err != nil {
		return result, err
	}
	if result.Outcome == Absent {
		return result, nil
	}
	if len(result.Refusals) > 0 {
		result.Outcome = Refused
		return result, nil
	}

	if _, err := headclone.Git(ctx, clone.Dir, "add", "--all"); err != nil {
		return result, err
	}
	if result.Diff, err = headclone.Git(ctx, clone.Dir, "diff", "--cached", "--binary"); err != nil {
		return result, err
	}
	if result.Diff == "" {
		result.Outcome = Unchanged
		return result, nil
	}
	names, err := headclone.Git(ctx, clone.Dir, "diff", "--cached", "--name-only")
	if err != nil {
		return result, err
	}
	result.Files = strings.Fields(names)
	result.Outcome = Changed

	// Both verbs read the checkout, so plan answers what apply would.
	if gitApply(ctx, root, result.Diff, "--check", "--reverse") == nil {
		result.Outcome = Unchanged
		return result, nil
	}
	dirty, err := headclone.Git(ctx, root, append([]string{"--no-optional-locks", "diff", "--name-only", "HEAD", "--"}, result.Files...)...)
	if err != nil {
		return result, err
	}
	if edited := strings.Fields(dirty); len(edited) > 0 {
		result.Outcome = Refused
		result.Refusals = append(result.Refusals, Refusal{Reason: fmt.Sprintf(
			"the checkout has uncommitted edits to %s, and the bump was planned from HEAD; commit or restore them, then run it again", strings.Join(edited, ", "))})
		return result, nil
	}
	if !write {
		return result, nil
	}

	if err := gitApply(ctx, root, result.Diff); err != nil {
		result.Outcome = Refused
		result.Refusals = append(result.Refusals, Refusal{Reason: "nothing was written: " + err.Error()})
		return result, nil
	}
	result.Applied = true
	return result, nil
}

// gitApply hands the diff to `git apply` in the checkout. git checks every
// hunk before it writes any, so the checkout gets every file or none. With
// --check --reverse it writes nothing, and succeeds where the checkout already
// holds the diff.
func gitApply(ctx context.Context, root, diff string, args ...string) error {
	args = append(append([]string{"-C", root, "apply", "--binary", "--whitespace=nowarn"}, args...), "-")
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
	cmd.Stdin = strings.NewReader(diff)
	cmd.WaitDelay = waitDelay
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("git apply stopped: %w", ctx.Err())
	}
	detail := lastLines(string(out), 4)
	if detail == "" {
		detail = err.Error()
	}
	return fmt.Errorf("git apply refused the diff: %s", detail)
}

// workspace is one bump in progress, in its clone.
type workspace struct {
	ctx    context.Context
	dir    string
	repo   config.Repo
	pin    Pin
	opts   Options
	result *Result
}

func (w *workspace) refuse(path string, line int, reason string) {
	w.result.Refusals = append(w.result.Refusals, Refusal{Path: path, Line: line, Reason: reason})
}

func (w *workspace) site(s Site) { w.result.Sites = append(w.result.Sites, s) }

// absent marks a bump that found nothing in the repo holding the pin.
func (w *workspace) absent() { w.result.Outcome = Absent }

// AbsentFrom says where a bump looked for the pin and found nothing holding it,
// as a clause such as "no package-lock.json in budget holds lodash".
func AbsentFrom(result Result) string {
	if stack, ok := locks[result.Kind]; ok {
		return fmt.Sprintf("no %s in %s holds %s", stack.noun, result.Repo, result.Name)
	}
	return fmt.Sprintf("no YAML file or Dockerfile in %s names the image %s", result.Repo, result.Name)
}

func (w *workspace) path(rel ...string) string {
	return filepath.Join(append([]string{w.dir}, rel...)...)
}

// tracked is every file git tracks in the clone whose name matches one of the
// glob patterns, at any depth.
func (w *workspace) tracked(patterns ...string) ([]string, error) {
	args := []string{"ls-files", "-z", "--"}
	for _, pattern := range patterns {
		args = append(args, ":(glob)"+pattern, ":(glob)**/"+pattern)
	}
	listed, err := headclone.Git(w.ctx, w.dir, args...)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, rel := range strings.Split(listed, "\x00") {
		if rel != "" && !slices.Contains(files, rel) {
			files = append(files, rel)
		}
	}
	slices.Sort(files)
	return files, nil
}

// waitDelay is how long a stopped tool may hold its pipes open.
const waitDelay = 5 * time.Second

// run runs one tool in dir, relative to the clone, and records it. The tool
// leads its own process group, because npm and uvx each run the real work as a
// child, and a stopped bump kills the group so nothing outlives the clone. A
// failure returns the tool's last lines, where it says why.
func (w *workspace) run(dir string, args ...string) error {
	_, err := w.output(dir, args...)
	return err
}

// output runs one tool as run does, and returns what it wrote to stdout.
func (w *workspace) output(dir string, args ...string) (string, error) {
	w.result.Commands = append(w.result.Commands, Command{Dir: dir, Args: args})
	cmd := exec.CommandContext(w.ctx, args[0], args[1:]...)
	cmd.Dir = w.path(dir)
	cmd.Env = append(gitenv.WithoutRepoTarget(os.Environ()), "NO_COLOR=1", "npm_config_update_notifier=false")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), nil
	}
	if w.ctx.Err() != nil {
		return "", fmt.Errorf("%s stopped: %w", args[0], w.ctx.Err())
	}
	detail := lastLines(stdout.String()+"\n"+stderr.String(), 8)
	if detail == "" {
		detail = err.Error()
	}
	return "", fmt.Errorf("%s failed: %s", strings.Join(args, " "), detail)
}

// restore puts files in the clone back to HEAD, for a bump that tries a second
// way after the first fell short.
func (w *workspace) restore(files ...string) error {
	_, err := headclone.Git(w.ctx, w.dir, append([]string{"restore", "--source=HEAD", "--staged", "--worktree", "--"}, files...)...)
	return err
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// lastLines is the last n non-blank lines of out, joined with " | ".
func lastLines(out string, n int) string {
	var kept []string
	for _, line := range strings.Split(ansiRE.ReplaceAllString(out, ""), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) > n {
		kept = kept[len(kept)-n:]
	}
	return strings.Join(kept, " | ")
}
