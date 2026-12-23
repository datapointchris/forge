// Package lint runs a repo's standard pre-commit hooks over every file it
// tracks and says what each run turned out to be.
//
// The hooks are the ones the generated CI's hooks job runs, read from the
// repo's committed config, and any that job leaves to a stack job. CI runs
// them over what a push changed, and this runs them over every file, so it can
// fail where CI passes. The question here is whether the repo is clean, and a
// commit only ever checked what it touched.
//
// Several hooks rewrite what they check, so they run in a throwaway clone of
// HEAD and never in the checkout. A checkout is where someone may be working,
// and a read across the portfolio must not edit it.
//
// Nothing here installs anything. A hook whose tool is absent reports Unknown
// rather than Failed: that is a statement about the machine, not the code.
package lint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/gitenv"
	"github.com/datapointchris/forge/headclone"
	"github.com/datapointchris/forge/precommit"
)

// Outcome is what linting one repo, or running one hook, turned out to be.
type Outcome string

const (
	Passed  Outcome = "passed"
	Failed  Outcome = "failed"
	NoHooks Outcome = "no_hooks"
	Unknown Outcome = "unknown"
)

// Hook is one hook's run. Output is kept for a hook that did not pass, whole,
// because the line explaining a failure is never the one a summary would keep.
type Hook struct {
	ID      string  `json:"id"`
	Outcome Outcome `json:"outcome"`
	Seconds float64 `json:"seconds"`
	Output  string  `json:"output,omitempty"`
}

// Result is one repo's run.
type Result struct {
	Repo    string  `json:"repo"`
	Outcome Outcome `json:"outcome"`
	Seconds float64 `json:"seconds"`
	Note    string  `json:"note,omitempty"`
	Hooks   []Hook  `json:"hooks,omitempty"`
}

// Timeout bounds one repo's hooks together. The slowest repo builds its Go
// linters cold inside this bound, so only a hook that has hung reaches it, and
// that hook reports `unknown`.
const Timeout = 10 * time.Minute

// waitDelay is how long a stopped command's pipes may stay open. A tool that
// outlives its group being killed is not waited on past it.
const waitDelay = 5 * time.Second

// HookRunner runs hooks by id in dir, in one start of pre-commit, and returns
// its exit code and its verbose output.
type HookRunner func(ctx context.Context, dir string, hooks []string) (code int, output string)

// Run lints one repo with pre-commit.
func Run(ctx context.Context, repo config.Repo) Result {
	if _, err := exec.LookPath("pre-commit"); err != nil {
		return Result{Repo: repo.Name, Outcome: Unknown, Note: "pre-commit is not installed here"}
	}
	return RunWith(ctx, repo, preCommit)
}

// RunRepos lints several repos concurrently, at most jobs at a time, and
// returns their results in the order given however they finished. jobs of zero
// means half the CPUs: each hook already spreads across cores, as a Go build or
// a type check does.
//
// A canceled ctx stops the running hooks and starts no more repos, so each
// clone is removed before the run returns. A repo never started reports
// unknown.
func RunRepos(ctx context.Context, repos []config.Repo, jobs int) []Result {
	if jobs < 1 {
		jobs = max(2, runtime.NumCPU()/2)
	}
	jobs = min(jobs, len(repos))

	results := make([]Result, len(repos))
	for i, repo := range repos {
		results[i] = Result{Repo: repo.Name, Outcome: Unknown, Note: "not started: interrupted"}
	}
	queue := make(chan int)
	var wg sync.WaitGroup
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range queue {
				results[i] = Run(ctx, repos[i])
			}
		}()
	}
dispatch:
	for i := range repos {
		select {
		case queue <- i:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(queue)
	wg.Wait()
	return results
}

// RunWith is Run with the hook runner exposed, so a test can stand in for
// pre-commit and still exercise the clone.
func RunWith(ctx context.Context, repo config.Repo, run HookRunner) Result {
	started := time.Now()
	result := lintRepo(ctx, repo, run)
	result.Repo = repo.Name
	result.Seconds = time.Since(started).Seconds()
	return result
}

func lintRepo(parent context.Context, repo config.Repo, run HookRunner) Result {
	root, err := config.ExpandTilde(repo.Path)
	if err != nil {
		return Result{Outcome: Unknown, Note: "cannot resolve the repo path: " + err.Error()}
	}
	committed, found, err := committedConfig(parent, root)
	if err != nil {
		return Result{Outcome: Unknown, Note: err.Error()}
	}
	if !found {
		return Result{Outcome: NoHooks, Note: "no " + precommit.ConfigPath + " at HEAD"}
	}
	hooks := ci.HooksToRun(committed)
	if len(hooks) == 0 {
		return Result{Outcome: NoHooks, Note: "the config holds no hook a standard block wrote"}
	}

	ctx, cancel := context.WithTimeout(parent, Timeout)
	defer cancel()
	tree, err := checkout(ctx, root, repo.Name)
	if err != nil {
		if stop := stopped(ctx); stop != "" {
			return Result{Outcome: Unknown, Note: stop + " preparing the clone"}
		}
		return Result{Outcome: Unknown, Note: err.Error()}
	}
	defer tree.remove()

	var result Result
	var last string
	result.Hooks, last = runHooks(ctx, tree.dir, hooks, run)
	result.Outcome, result.Note = summarize(result.Hooks)
	if stop := stopped(ctx); stop != "" {
		note := stop + " before any hook ran"
		if ran := len(result.Hooks); ran > 0 {
			note = fmt.Sprintf("%s during %s; %d of %d hooks never ran", stop, last, len(hooks)-ran, len(hooks))
		}
		result.Note = strings.Join(slices.DeleteFunc([]string{note, result.Note}, func(s string) bool { return s == "" }), "; ")
		if result.Outcome == Passed {
			result.Outcome = Unknown
		}
	}
	return result
}

// runHooks runs every hook in one start of pre-commit, because each start costs
// more than most hooks do. It runs a hook alone only where that run printed no
// result for it. One environment that cannot be set up is such a case: it ends
// the shared run before any hook starts.
//
// It returns the hooks that ran, in order, and the last one it was in. A
// stopped run leaves out each hook after that one that has no result.
func runHooks(ctx context.Context, dir string, hooks []string, run HookRunner) (ran []Hook, last string) {
	if ctx.Err() != nil {
		return nil, ""
	}
	results := runTogether(ctx, dir, hooks, run)
	for _, id := range hooks {
		hook, ok := results[id]
		if !ok {
			if last != "" {
				continue
			}
			hook = Hook{ID: id, Outcome: Unknown}
			if ctx.Err() == nil {
				hook = runTogether(ctx, dir, []string{id}, run)[id]
			}
			if ctx.Err() != nil {
				last = id
			}
		}
		ran = append(ran, hook)
	}
	if last == "" {
		last = hooks[len(hooks)-1]
	}
	return ran, last
}

// runTogether is one start of pre-commit, as the result of each hook it
// printed one for. A run of a single hook always has a result: where none was
// printed, the exit code and the whole output say why.
func runTogether(ctx context.Context, dir string, hooks []string, run HookRunner) map[string]Hook {
	started := time.Now()
	code, output := run(ctx, dir, hooks)
	results := readResults(output)
	if len(hooks) > 1 {
		return results
	}
	id := hooks[0]
	if _, ok := results[id]; !ok {
		hook := Hook{ID: id, Outcome: Unknown, Seconds: time.Since(started).Seconds(), Output: output}
		if ctx.Err() == nil && code != 0 && code != preCommitSetupFailed {
			hook.Outcome = failure(output)
		}
		results[id] = hook
	}
	return results
}

var (
	// statusRE is the line pre-commit prints as a hook ends: its name, dots, and
	// what it turned out to be.
	statusRE = regexp.MustCompile(`^.*(?:\.(Passed|Failed|Skipped)|(\(no files to check\)Skipped))$`)
	// resultIDRE is the line after it under --verbose.
	resultIDRE = regexp.MustCompile(`^- hook id: (\S+)$`)
	durationRE = regexp.MustCompile(`(?m)^- duration: ([0-9.]+)s$`)
)

// readResults reads each hook's result from pre-commit's verbose output, by id.
//
// A hook with no file to check passed. One that SKIP named has no result,
// because it never ran. Two hooks can share an id, as the scripts and python
// ruff-format hooks do, and their results are read as one.
func readResults(output string) map[string]Hook {
	results := map[string]Hook{}
	lines := strings.SplitAfter(output, "\n")
	var id, status string
	var from int
	record := func(to int) {
		if id == "" || status == "Skipped" {
			return
		}
		section := strings.Join(lines[from:to], "")
		hook := Hook{ID: id, Outcome: Passed}
		if m := durationRE.FindStringSubmatch(section); m != nil {
			hook.Seconds, _ = strconv.ParseFloat(m[1], 64)
		}
		if status == "Failed" {
			hook.Outcome, hook.Output = failure(section), section
		}
		if earlier, ok := results[id]; ok {
			hook = together(earlier, hook)
		}
		results[id] = hook
	}
	for i := 0; i+1 < len(lines); i++ {
		ended := statusRE.FindStringSubmatch(strings.TrimSuffix(lines[i], "\n"))
		named := resultIDRE.FindStringSubmatch(strings.TrimSuffix(lines[i+1], "\n"))
		if ended == nil || named == nil {
			continue
		}
		record(i)
		id, status, from = named[1], ended[1], i
	}
	record(len(lines))
	return results
}

// together is one result for two hooks sharing an id. A failure outranks a hook
// that could not run, as it does across a repo.
func together(a, b Hook) Hook {
	outcome, _ := summarize([]Hook{a, b})
	return Hook{ID: a.ID, Outcome: outcome, Seconds: a.Seconds + b.Seconds, Output: a.Output + b.Output}
}

// stopped says why ctx ended, or nothing while it runs.
func stopped(ctx context.Context) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "hit the " + Timeout.String() + " limit"
	case ctx.Err() != nil:
		return "interrupted"
	default:
		return ""
	}
}

// missingToolRE is how pre-commit reports a hook whose tool is not on PATH:
// its own message for a `language: system` entry, or the shell's exit 127 for
// an entry that runs one through `bash -c`.
var missingToolRE = regexp.MustCompile("Executable `[^`]+` not found|- exit code: 127\\b")

// preCommitSetupFailed is pre-commit's exit when it could not run at all, as
// when a hook's environment cannot be fetched offline. Its output says why.
const preCommitSetupFailed = 3

// failure is what a hook that did not pass turned out to be, from its output.
func failure(output string) Outcome {
	if missingToolRE.MatchString(output) {
		return Unknown
	}
	return Failed
}

// summarize is a repo's outcome from its hooks'. A failure outranks a hook
// that could not run, because the failure is a finding in the code either way.
func summarize(hooks []Hook) (Outcome, string) {
	var failed, unknown []string
	for _, hook := range hooks {
		switch hook.Outcome {
		case Failed:
			failed = append(failed, hook.ID)
		case Unknown:
			unknown = append(unknown, hook.ID)
		}
	}
	var notes []string
	if len(failed) > 0 {
		notes = append(notes, "failed: "+strings.Join(failed, ", "))
	}
	if len(unknown) > 0 {
		notes = append(notes, "could not run: "+strings.Join(unknown, ", "))
	}
	note := strings.Join(notes, "; ")
	switch {
	case len(failed) > 0:
		return Failed, note
	case len(unknown) > 0:
		return Unknown, note
	default:
		return Passed, note
	}
}

// failFastRE is a config's fail_fast, its own or one hook's.
var failFastRE = regexp.MustCompile(`(?m)^(\s*(?:- )?fail_fast:).*$`)

// preCommit runs the given hooks over every tracked file in the clone at dir.
//
// pre-commit takes one hook id or none, so SKIP names every other hook the
// config declares. A generated config sets fail_fast, and that would leave each
// hook after the first failure without a result. So the run reads a copy with
// it off, kept in the clone's .git where no hook checks it.
func preCommit(ctx context.Context, dir string, hooks []string) (int, string) {
	committed, err := os.ReadFile(filepath.Join(dir, precommit.ConfigPath))
	if err != nil {
		return preCommitSetupFailed, err.Error()
	}
	runsAll := filepath.Join(dir, ".git", "forge-lint-config.yaml")
	if err := os.WriteFile(runsAll, failFastRE.ReplaceAll(committed, []byte("$1 false")), 0o600); err != nil {
		return preCommitSetupFailed, err.Error()
	}
	cmd := bounded(ctx, dir, "pre-commit", "run", "--all-files", "--verbose", "--color=never", "--config", runsAll)
	cmd.Env = append(cmd.Env, "SKIP="+strings.Join(otherHooks(committed, hooks), ","))
	output, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(output)
	}
	code := 1
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() > 0 {
		code = cmd.ProcessState.ExitCode()
	}
	return code, string(output)
}

// otherHooks is each hook id the config declares that hooks does not name. It
// is parsed as YAML because a repo writes its custom sections by hand, in any
// layout. A config that does not parse names none, and pre-commit refuses it.
func otherHooks(committed []byte, hooks []string) []string {
	var declared struct {
		Repos []struct{ Hooks []struct{ ID string } }
	}
	if err := yaml.Unmarshal(committed, &declared); err != nil {
		return nil
	}
	var others []string
	for _, repo := range declared.Repos {
		for _, hook := range repo.Hooks {
			if !slices.Contains(hooks, hook.ID) {
				others = append(others, hook.ID)
			}
		}
	}
	return others
}

// bounded is a command ctx stops whole. pre-commit and npm each run a tool as
// their child, and killing only them leaves the tool running in a clone about
// to be removed, holding the output pipe the wait is reading. So the command
// leads its own process group, and stopping it kills the group.
func bounded(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(hookEnv(os.Environ()), "NO_COLOR=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	return cmd
}

// hookEnv is the environment a hook runs in. SKIP is dropped because a value
// left in the caller's shell would pass a hook by not running it.
func hookEnv(env []string) []string {
	var kept []string
	for _, entry := range gitenv.WithoutRepoTarget(env) {
		if !strings.HasPrefix(entry, "SKIP=") {
			kept = append(kept, entry)
		}
	}
	return kept
}

// committedConfig is the pre-commit config at HEAD, and whether there is one.
// The working tree's copy is not read: the clone is HEAD, and an edit nobody
// committed is not what CI runs either.
func committedConfig(ctx context.Context, root string) (string, bool, error) {
	if _, err := headclone.Git(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err != nil {
		return "", false, fmt.Errorf("no commit to lint: %w", err)
	}
	listed, err := headclone.Git(ctx, root, "ls-tree", "--name-only", "HEAD", "--", precommit.ConfigPath)
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(listed) == "" {
		return "", false, nil
	}
	body, err := headclone.Git(ctx, root, "show", "HEAD:"+precommit.ConfigPath)
	if err != nil {
		return "", false, err
	}
	return body, true, nil
}

// clone is a throwaway checkout of one repo's HEAD.
type clone struct{ dir string }

// checkout clones root's HEAD under forge's cache, then mirrors each package's
// installed node_modules into it.
func checkout(ctx context.Context, root, name string) (clone, error) {
	made, err := headclone.Make(ctx, root, "lint", name)
	if err != nil {
		return clone{}, err
	}
	if err := prepareNodePackages(ctx, root, made.Dir); err != nil {
		made.Remove()
		return clone{}, err
	}
	return clone{dir: made.Dir}, nil
}

// remove deletes the clone. Each link in a mirrored node_modules goes as a
// link, and what it points at stays.
func (c clone) remove() {
	headclone.Clone{Dir: c.dir}.Remove()
}

// prepareNodePackages gives each package in the clone the checkout's installed
// dependencies, then runs its postinstall script where it has one. The vue
// hooks run npm scripts whose tools resolve in node_modules, and an install per
// run would cost more than the lint. npm ci runs postinstall in CI, and Nuxt's
// generates the types the typecheck reads, so running it here makes those
// types HEAD's. A package with nothing installed is left bare, and its hooks
// report the tool missing.
//
// The packages are listed from the clone's index, which is HEAD. One staged in
// the checkout and not yet committed has no directory in the clone.
func prepareNodePackages(ctx context.Context, root, dir string) error {
	listed, err := headclone.Git(ctx, dir, "ls-files", "-z", "--", ":(glob)**/package.json")
	if err != nil {
		return err
	}
	for _, rel := range strings.Split(listed, "\x00") {
		if rel == "" {
			continue
		}
		pkg := filepath.Dir(rel)
		installed := filepath.Join(root, pkg, "node_modules")
		if info, err := os.Stat(installed); err != nil || !info.IsDir() {
			continue
		}
		modules := mirror{root: root, clone: dir, installed: installed, node: filepath.Join(dir, pkg, "node_modules")}
		if err := modules.fill(modules.installed, modules.node, true); err != nil {
			return err
		}
		if err := postinstall(ctx, filepath.Join(dir, pkg)); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
	}
	return nil
}

// mirror builds one package's node_modules in the clone from the checkout's.
// A link to the whole directory would send every cache a tool keeps there —
// vue-tsc's build info under .tmp, jiti's transpiled config under .cache —
// into the checkout. So node_modules is a directory of the clone's own, holding
// a link per installed entry, and the caches are created there instead.
type mirror struct {
	root, clone     string // the checkout and its clone
	installed, node string // the checkout's node_modules and the clone's
}

// fill mirrors from into to. At the top level, a dot-directory other than .bin
// is a cache and is left out. .bin and each @scope directory are rebuilt one
// level down, because they hold the links npm makes.
func (m mirror) fill(from, to string, top bool) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	if err := os.Mkdir(to, 0o755); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		src, dst := filepath.Join(from, name), filepath.Join(to, name)
		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			err = m.relink(src, dst)
		case top && isCache(name) && entry.IsDir():
			continue
		case top && (name == ".bin" || strings.HasPrefix(name, "@")) && entry.IsDir():
			err = m.fill(src, dst, false)
		default:
			err = os.Symlink(src, dst)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// relink recreates a link npm made, where linking through it would resolve in
// the checkout. A workspace package is one: node_modules/shared -> ../shared
// would lint the checkout's working tree, so a target in the repo's source
// points at the clone's copy, which is HEAD's. A target in the installed
// packages points at the clone's mirror of it, so a .bin entry reaches a
// workspace package the same way. Anything else keeps its target.
func (m mirror) relink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(src), target)
	}
	if rel, ok := within(m.installed, target); ok {
		if first, _, _ := strings.Cut(rel, string(filepath.Separator)); !isCache(first) {
			target = filepath.Join(m.node, rel)
		}
	} else if rel, ok := within(m.root, target); ok && !slices.Contains(strings.Split(rel, string(filepath.Separator)), "node_modules") {
		target = filepath.Join(m.clone, rel)
	}
	return os.Symlink(target, dst)
}

func isCache(name string) bool { return strings.HasPrefix(name, ".") && name != ".bin" }

// within is path relative to base, and whether it lies inside base.
func within(base, path string) (string, bool) {
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// postinstall runs the package's postinstall script in the clone, if it has
// one.
func postinstall(ctx context.Context, pkg string) error {
	body, err := os.ReadFile(filepath.Join(pkg, "package.json"))
	if err != nil {
		return err
	}
	var manifest struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		return fmt.Errorf("reading its scripts: %w", err)
	}
	if manifest.Scripts["postinstall"] == "" {
		return nil
	}
	if output, err := bounded(ctx, pkg, "npm", "run", "postinstall").CombinedOutput(); err != nil {
		lines := strings.Split(strings.TrimSpace(string(output)), "\n")
		return fmt.Errorf("npm run postinstall: %w: %s", err, lines[len(lines)-1])
	}
	return nil
}
