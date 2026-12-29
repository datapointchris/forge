package dies

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// CI generates .github/workflows/validate.yml from the standard blocks.
//
// One job per declared component, so a repo's separate modules validate in
// parallel and a failure names which one broke. Repos with elaborate pipelines
// keep those as their own workflow files; this one is additive, and callable
// via workflow_call so a release workflow can gate on it.
//
// validate.yml, deliberately not ci.yml: ci.yml is the name a hand-written
// pipeline takes by default, and generating over one would destroy work
// nothing could recover.
//
// The generator runs across the portfolio, so the pre-rollout gate is
// `forge repos check ci` rather than a separate die.
type CI struct{}

func (CI) Name() string { return "ci" }

func (CI) Description() string {
	return "Generate .github/workflows/validate.yml from the standard CI blocks: one job per declared component for what no hook checks, such as its tests, and one running every standard pre-commit hook. Reports a hand-written pipeline rather than overwriting it, and a self-hosted caller whose caches need a HOMELAB_REGISTRY variable the repo lacks."
}

func (CI) Tags() []string { return []string{"ci", "actions", "standardization", "golden-path"} }

// ReadsOutputOf names the precommit die. The hooks job takes its step list from
// that die's config. apply measures this die again after that die writes, so
// one apply lands a new block's hook and the step that runs it in CI.
func (CI) ReadsOutputOf() []string { return []string{PreCommit{}.Name()} }

type ciState struct {
	applicable bool
	reason     string
	// files are every file this die owns in this repo, in the order they must
	// be written.
	files []generatedFile
	// runner is the runner the workflow names, for the row a converged repo
	// shows.
	runner ci.Runner
	// repinned are the repo's own workflows, each wanting the declared pins
	// and nothing else changed.
	repinned []generatedFile
	blockers []reconcile.Change
	// registryVariable is what was found of ci.CacheRegistryVariable. It names
	// no file, so it holds back no write and leaves the summary's claim about
	// validate.yml alone.
	registryVariable []reconcile.Change
}

func (s ciState) Summary() string {
	if !s.applicable {
		return s.reason
	}
	if anyUnmeasured(s.blockers) {
		return "validate.yml not checked"
	}
	if s.runner.IsSelfHosted() {
		return "validate.yml current, on the self-hosted runner " + string(s.runner)
	}
	return "validate.yml current"
}

func (CI) Observe(ctx context.Context, t reconcile.Target) (reconcile.Observation, error) {
	// Checked first, because a maintained directory declares components too.
	// Without this, a directory declaring python and shell grows a
	// .github/workflows/validate.yml that nothing will ever run.
	if !t.Versioned() {
		return ciState{reason: "not a git repo, so no workflow would run"}, nil
	}

	// A repo declaring no components still has hooks when forge maintains its
	// pre-commit config, and those are owed the hooks job like anyone's.
	// Generate answers ErrNoJobs where there is neither.
	preCommitConfig := committedPreCommit(t)
	var components []config.Component
	if t.Repo.Toolchain != nil {
		components = t.Repo.Toolchain.Components
	}

	root := t.Repo.Path
	blocksFS, err := subFS(t.Assets.CI, ".")
	if err != nil {
		return nil, err
	}

	// The existing file is read for its custom sections only when it is one of
	// ours; a hand-written file contributes nothing and is reported instead.
	var existing string
	if data, err := os.ReadFile(filepath.Join(root, ci.WorkflowPath)); err == nil && !handWritten(root, ci.WorkflowPath) {
		existing = string(data)
	}

	var (
		runnerLabels  []string
		release       bool
		docker        ci.DockerChecks
		imageProblems []string
	)
	if t.Repo.Toolchain != nil {
		runnerLabels = t.Repo.Toolchain.RunnerLabels
		release = t.Repo.Toolchain.ReleaseRunnerSets
		docker.StackSmoke = t.Repo.Toolchain.StackSmoke
		docker.ImageBuilds, imageProblems = ci.ReleaseImageBuilds(root, t.Repo.Toolchain.ImageBuilds)
	}
	runners, err := ci.RunnersFor(t.Repo.IsPrivate(), runnerLabels, t.Assets.Manifest)
	if err != nil {
		return nil, err
	}
	if runners, err = runners.WithComponentLabels(t.Repo.Name, components); err != nil {
		return nil, err
	}
	if runners, err = runners.WithReleaseRuns(t.Repo.Name, release); err != nil {
		return nil, err
	}
	isApp := func(component config.Component) bool {
		return fileExists(filepath.Join(root, component.Dir, ci.SwiftAppProject))
	}
	if runners, err = runners.WithSwift(t.Repo.Name, t.Assets.Manifest, components, isApp); err != nil {
		return nil, err
	}
	runner := runners.Jobs
	customSections := precommit.ExtractCustomSections(existing)
	fleetPython, _ := t.Assets.Manifest.RuntimeVersion("python")
	wanted, err := ci.Generate(blocksFS, t.Assets.Manifest, components, preCommitConfig,
		customSections, ci.ReleaseGatesOnValidate(root), ci.PythonFloors(root, components, fleetPython), runners, docker)
	if errors.Is(err, ci.ErrNoJobs) {
		return ciState{reason: "no component has a CI block and the committed pre-commit config names no hook to run"}, nil
	}
	if err != nil {
		return nil, err
	}

	// Its content depends on the runner, so a repo that stops being private
	// sees the pool come out of it as a change to this file.
	lintConfig := ci.ActionlintConfig(t.Assets.Manifest, runner)
	state := ciState{
		applicable: true,
		runner:     runner,
		files: []generatedFile{
			readGenerated(root, ci.ActionlintConfigPath, lintConfig),
			readGenerated(root, ci.WorkflowPath, wanted),
		},
	}

	state.repinned = repinnedWorkflows(root, t.Assets.Manifest)

	// An image the registry names and validation cannot build would pass the
	// pull request without its build, so the workflow waits until the entry
	// or the release job is fixed.
	for _, problem := range imageProblems {
		state.blockers = append(state.blockers, blocker(ci.WorkflowPath, problem))
	}

	for _, file := range state.files {
		if !handWritten(root, file.rel) {
			continue
		}
		finding := blocker(file.rel, fmt.Sprintf("%s has no %s stamp; expected the file forge generates", file.rel, stampMark))
		switch {
		case file.rel == ci.WorkflowPath:
			finding.Advice = "move its jobs into custom sections, then delete it and run apply"
		case !file.wanted():
			finding.Detail = fmt.Sprintf("%s has no %s stamp and is not part of the standard; expected it absent", file.rel, stampMark)
		}
		state.blockers = append(state.blockers, finding)
	}

	// jactionlint reads both spellings and prefers the one forge writes, so a
	// generated .yaml silently overrides a hand-written .yml rather than being
	// refused by it. The blocker is filed against the path forge would write,
	// which is what suppresses that write; the detail names the file that is
	// actually there.
	if handWritten(root, ci.ActionlintConfigAltPath) {
		state.blockers = append(state.blockers, blocker(ci.ActionlintConfigPath, fmt.Sprintf(
			"%s is hand-written, and the %s forge writes would override it; expected only %s",
			ci.ActionlintConfigAltPath, ci.ActionlintConfigPath, ci.ActionlintConfigPath)))
	}

	// Reported, not a problem: a bespoke pipeline is a repo's own, and the
	// generated workflow is additive beside it. Worth saying because the two
	// can duplicate jobs.
	if handWritten(root, ".github/workflows/ci.yml") {
		state.blockers = append(state.blockers, blocker(".github/workflows/ci.yml",
			".github/workflows/ci.yml is hand-written and runs beside "+ci.WorkflowPath+"; expected no job in it that "+ci.WorkflowPath+" also runs"))
	}

	// The vue setup reads its Node version from this file, and setup-node fails
	// before installing anything when it is missing. A node component takes the
	// same setup. A job that can never start reports as a red run, so the
	// workflow is not written until the file is.
	if declaresCategory(components, config.StackVue) && !fileExists(filepath.Join(root, ci.NodeVersionFile)) {
		state.blockers = append(state.blockers, blocker(ci.WorkflowPath, fmt.Sprintf(
			"missing file: %s, which the vue or node setup reads; expected it at the repo root, naming the Node major the Dockerfile builds on",
			ci.NodeVersionFile)))
	}

	// A new repo often takes forge's commit before its project file lands, and
	// the job opening on that file would fail every push until it does.
	for _, component := range components {
		rels := ci.ProjectFiles(component)
		if len(rels) == 0 || slices.ContainsFunc(rels, func(rel string) bool { return fileExists(filepath.Join(root, rel)) }) {
			continue
		}
		state.blockers = append(state.blockers, blocker(ci.WorkflowPath, fmt.Sprintf(
			"missing file: %s, which the %s job reads first; expected it in the component's directory",
			strings.Join(rels, " or "), ci.JobName(component))))
	}

	// A custom section is the one part of the workflow nothing else can
	// recreate, so the write waits until each one has a job to sit beside.
	if orphaned := ci.OrphanedSections(customSections, wanted); len(orphaned) > 0 {
		state.blockers = append(state.blockers, blocker(ci.WorkflowPath, fmt.Sprintf(
			"%s has custom sections for jobs it does not have (%s); expected each marker to name a job that exists, such as before:%s",
			ci.WorkflowPath, strings.Join(orphaned, ", "), ci.HooksJob)))
	}

	// Only where the repo takes the self-hosted runner. A public repo's custom
	// section naming something else is that section's business, and a hosted
	// job there runs.
	if runner.IsSelfHosted() {
		if foreign := ci.ForeignRunners(wanted, runner); len(foreign) > 0 {
			state.blockers = append(state.blockers, blocker(ci.WorkflowPath, fmt.Sprintf(
				"a custom section in %s puts %s; expected every job on the self-hosted runner",
				ci.WorkflowPath, strings.Join(foreign, ", "))))
		}
	}

	// In a repo not declared private, a job asking for a self-hosted runner
	// would run a fork's pull request inside the private network. jactionlint 2
	// accepts it, so this is the check that refuses it.
	if !runner.IsSelfHosted() {
		workflows := append([]generatedFile{{rel: ci.WorkflowPath, have: wanted}}, state.repinned...)
		for _, file := range workflows {
			if jobs := ci.SelfHostedJobs(file.have); len(jobs) > 0 {
				state.blockers = append(state.blockers, blocker(file.rel, fmt.Sprintf(
					"%s runs %s on a self-hosted runner; expected no self-hosted job in a repo not declared private",
					file.rel, strings.Join(jobs, ", "))))
			}
		}
	}

	if t.Assets.SharedValidate != nil {
		state.blockers = append(state.blockers, sharedReleaseFindings(ctx, t.Assets, wanted)...)
	}
	if t.Assets.RepoVariableIsSet != nil {
		state.registryVariable = registryVariableFindings(ctx, t, wanted)
	}

	if unexpandedPlaceholder(wanted) {
		state.blockers = append(state.blockers, blockerWithFix("generated workflow",
			"the workflow forge would write has an unfilled {{ placeholder; expected every placeholder filled",
			"fix the block in forge, because nothing in this repo fills it"))
	}
	finding, err := lintWorkflow(ctx, wanted, lintConfig)
	switch {
	case err != nil:
		state.blockers = append(state.blockers, notValidated("generated workflow", err))
	case finding != "":
		state.blockers = append(state.blockers, actionlintFinding(ctx, "jactionlint", "generated workflow", finding, t.Assets.Manifest))
	}

	// A hand-written lint config is the one the repo's own jactionlint hook
	// reads, and forge never edits it, so it may not declare the hosted image.
	// A workflow it refuses fails every commit, so that write waits until the
	// repo's config accepts it. forge owns all of validate.yml, so any finding
	// holds it back. It owns only the pins of a hand-written workflow, so that
	// one is held back only when the repin is what the config refuses.
	if ownPath, own, ok := ownLintConfig(root); ok {
		finding, err := lintWorkflow(ctx, wanted, own)
		switch {
		case err != nil:
			state.blockers = append(state.blockers, notValidated("generated workflow under "+ownPath, err))
		case finding != "":
			state.blockers = append(state.blockers, actionlintFinding(ctx, ownPath, ci.WorkflowPath, finding, t.Assets.Manifest))
		}
		var kept []generatedFile
		for _, file := range state.repinned {
			finding, err := repinRefusal(ctx, file, own)
			switch {
			case err != nil:
				state.blockers = append(state.blockers, notValidated("repinned "+file.rel, err))
			case finding != "":
				state.blockers = append(state.blockers, actionlintFinding(ctx, ownPath, file.rel, finding, t.Assets.Manifest))
				continue
			}
			kept = append(kept, file)
		}
		state.repinned = kept
	}

	return state, nil
}

// sharedReleaseFindings holds the caller back where the release of the shared
// workflow that it pins cannot run it. forge renders the caller from its own
// blocks, and the caller runs whatever release the declaration pins, so a new
// input lands in callers before any release takes it. Where that release went
// unread, the caller is reported unmeasured and still written, as a missing
// validator leaves it.
func sharedReleaseFindings(ctx context.Context, assets reconcile.Assets, caller string) []reconcile.Change {
	action, _ := assets.Manifest.ActionFor(ci.SharedValidateUses)
	release := filepath.Base(ci.SharedValidatePath) + "@" + action.Version
	shared, err := assets.SharedValidate(ctx, cmp.Or(action.Sha, action.Version))
	if err != nil {
		return []reconcile.Change{notValidated(release, fmt.Errorf("%s went unread, so the inputs it takes are unknown: %w", release, err))}
	}
	lacks, err := ci.ReleaseLacks(caller, shared)
	if err != nil {
		return []reconcile.Change{notValidated(release, err)}
	}
	if len(lacks) == 0 {
		return nil
	}
	return []reconcile.Change{blockerWithFix(ci.WorkflowPath,
		fmt.Sprintf("%s passes %s, which %s does not take; expected only what the pinned release declares", ci.WorkflowPath, strings.Join(lacks, ", "), release),
		"release "+ci.SharedWorkflowsRepo+" from forge's shared-validate render, then pin that release and move the stamp")}
}

// SharedValidateFromGitHub reads the shared workflow through gh, once per ref
// for the life of the process, because every repo in a walk pins one release.
func SharedValidateFromGitHub() func(ctx context.Context, ref string) (string, error) {
	type read struct {
		content string
		err     error
	}
	var (
		mu   sync.Mutex
		done = map[string]read{}
	)
	return func(ctx context.Context, ref string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if r, ok := done[ref]; ok {
			return r.content, r.err
		}
		content, err := runIn(ctx, "", "gh", "api", "-H", "Accept: application/vnd.github.raw",
			"repos/"+ci.SharedWorkflowsRepo+"/contents/"+ci.SharedValidatePath+"?ref="+ref)
		if ctx.Err() == nil {
			done[ref] = read{content, err}
		}
		return content, err
	}
}

// registryVariableFindings names a missing ci.CacheRegistryVariable where the
// caller restores and saves its caches through it. GitHub reads an unset
// variable as empty, and every cache step then skips, so the repo's jobs run
// cold with nothing failing. The registry's address is homelab's, so forge
// reports the gap and never sets the variable.
func registryVariableFindings(ctx context.Context, t reconcile.Target, caller string) []reconcile.Change {
	item := ci.CacheRegistryVariable
	caches, err := ci.CachesThroughRegistryVariable(caller)
	if err != nil {
		return []reconcile.Change{notValidated(item, err)}
	}
	if !caches {
		return nil
	}
	repo, unknown, outOfScope, err := observeGitHub(ctx, t, item)
	switch {
	case err != nil:
		return []reconcile.Change{notValidated(item, err)}
	case unknown != nil || outOfScope != "":
		return unknown
	}
	set, err := t.Assets.RepoVariableIsSet(ctx, repo.slug, item)
	switch {
	case errors.Is(err, errVariableReadsRefusedBefore):
		return nil
	case err != nil:
		return []reconcile.Change{notValidated(item, err)}
	case set:
		return nil
	}
	return []reconcile.Change{{
		Item:    item,
		Verdict: reconcile.Missing,
		Repair:  reconcile.ByHand,
		Detail: fmt.Sprintf("missing repository variable: %s, so %s restores and saves no cache; expected it to name the registry that holds the CI cache archives",
			item, ci.WorkflowPath),
		Advice: fmt.Sprintf("gh variable set %s -R %s --body <registry host:port>", item, repo.slug),
	}}
}

// errVariableReadsRefusedBefore is a variable read skipped because GitHub
// already refused this process's token a read of another repo's variables. The
// token is the same for every repo, so the refusal is reported on the first
// repo that met it and nowhere else.
var errVariableReadsRefusedBefore = errors.New("GitHub already refused this token a read of repository variables")

// RepoVariableIsSetFromGitHub reads repository variables through gh, once per
// repo and variable for the life of the process, because apply measures a
// repo again before each write.
//
// A token without the variables permission is refused on every repo alike.
// The first refusal comes back as the reason nothing was checked, and every
// other repo's read is skipped with errVariableReadsRefusedBefore.
func RepoVariableIsSetFromGitHub() func(ctx context.Context, slug, name string) (bool, error) {
	type read struct {
		set, refused bool
		err          error
	}
	var (
		mu        sync.Mutex
		done      = map[string]read{}
		refusedAt string
	)
	return func(ctx context.Context, slug, name string) (bool, error) {
		key := slug + " " + name
		mu.Lock()
		if r, ok := done[key]; ok {
			mu.Unlock()
			return r.set, r.err
		}
		if refusedAt != "" {
			mu.Unlock()
			return false, errVariableReadsRefusedBefore
		}
		mu.Unlock()

		value, err := runIn(ctx, "", "gh", "api", "repos/"+slug+"/actions/variables/"+name, "--jq", ".value")
		var r read
		switch {
		case err == nil:
			r.set = value != ""
		case strings.Contains(err.Error(), "(HTTP 404)"):
		case strings.Contains(err.Error(), "(HTTP 403)") && strings.Contains(err.Error(), "Resource not accessible"):
			r.refused = true
			r.err = unmeasurable{"GitHub refuses this token a read of repository variables, so no repo's " + name + " was checked in this run"}
		default:
			r.err = unmeasurable{"could not read " + slug + "'s variable " + name}
		}

		mu.Lock()
		defer mu.Unlock()
		if r.refused {
			if refusedAt != "" && refusedAt != key {
				return false, errVariableReadsRefusedBefore
			}
			refusedAt = key
		}
		if ctx.Err() == nil {
			done[key] = r
		}
		return r.set, r.err
	}
}

// repinRefusal is what a lint config refuses in a hand-written workflow once
// forge moves its pins, or "" where it accepts them. It is "" too where the
// config already refuses the workflow as it stands, because the repin is not
// the cause there.
func repinRefusal(ctx context.Context, file generatedFile, config string) (string, error) {
	if file.matches() {
		return "", nil
	}
	if standing, err := lintWorkflowAt(ctx, file.rel, file.have, config); err != nil || standing != "" {
		return "", err
	}
	return lintWorkflowAt(ctx, file.rel, file.want, config)
}

// ownLintConfig is the hand-written jactionlint config a repo carries, at the
// spelling jactionlint prefers when both are present.
func ownLintConfig(root string) (rel, content string, ok bool) {
	for _, rel := range []string{ci.ActionlintConfigPath, ci.ActionlintConfigAltPath} {
		if !handWritten(root, rel) {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(root, rel)); err == nil {
			return rel, string(data), true
		}
	}
	return "", "", false
}

// declaresCategory is whether a component lints with the category's blocks,
// which a node component does with vue's.
func declaresCategory(components []config.Component, category string) bool {
	return slices.ContainsFunc(components, func(c config.Component) bool { return precommit.StackToCategory(c.Stack) == category })
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// committedPreCommit is the pre-commit config a repo carries where forge
// maintains it, and "" elsewhere.
//
// The hooks job runs this file rather than the config the precommit die would
// write. The two differ wherever that die is blocked or not yet applied, and a
// job naming a hook the file lacks fails every run with "No hook with id".
func committedPreCommit(t reconcile.Target) string {
	data, err := os.ReadFile(filepath.Join(t.Repo.Path, precommit.ConfigPath))
	if err != nil {
		return ""
	}
	if _, basis := maintained(t.Repo.Toolchain, string(data)); !basis.applicable() {
		return ""
	}
	return string(data)
}

// repinnedWorkflows is every workflow forge did not write, each with the
// declared pins applied and each job calling the generated workflow granted
// what it asks for.
//
// A version bump has to reach these too, or a release job runs an older action
// than the validation it gates on. Only the pin lines and a calling job's
// permissions change. The rest of the file is the repo's own, so a hand-written
// workflow is otherwise never touched.
func repinnedWorkflows(root string, manifest *toolchain.Toolchain) []generatedFile {
	dir := filepath.Dir(ci.WorkflowPath)
	entries, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return nil
	}
	var files []generatedFile
	for _, entry := range entries {
		rel := filepath.ToSlash(filepath.Join(dir, entry.Name()))
		// A hand-written file at the generated path is reported whole instead.
		if ext := filepath.Ext(rel); entry.IsDir() || (ext != ".yml" && ext != ".yaml") || rel == ci.WorkflowPath || !handWritten(root, rel) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		have := string(data)
		files = append(files, generatedFile{rel: rel, want: ci.GrantValidateCallers(manifest.ApplyWorkflowPins(have)), have: have, exists: true})
	}
	return files
}

// pinnedActionlint is the version the declaration pins the jactionlint hook to,
// or "" when the manifest does not name it.
func pinnedActionlint(manifest *toolchain.Toolchain) string {
	if manifest == nil {
		return ""
	}
	for _, hook := range manifest.Hooks {
		if hook.Repo == ci.ActionlintHookRepo {
			return hook.Rev
		}
	}
	return ""
}

// installedActionlint is the version on PATH, or "" when it cannot be read.
//
// The hook pins `v1.8.2`, and a release may print its version with the v or
// without it, so the leading v is trimmed from both sides before they are
// compared.
func installedActionlint(ctx context.Context) string {
	out, err := runIn(ctx, os.TempDir(), "jactionlint", "--version")
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(out, "\n")
	return strings.TrimPrefix(strings.TrimSpace(line), "v")
}

// lintWorkflow runs jactionlint against the generated content in a throwaway
// repo. A schema-valid workflow can still be rejected at runtime, and this is
// the check `pre-commit validate-config`'s equivalent cannot make.
//
// config is a jactionlint configuration, written into the throwaway repo
// alongside the workflow. Nothing a repo carries on disk reaches this
// directory, so without it a workflow naming the self-hosted pool or the
// pinned image is rejected here as an unknown label — before plan can show the
// diff or apply can write it, and for every repo at once.
//
// The config handed in is either the one the repo is owed, so this lints what
// would be written rather than a guess, or the repo's own hand-written one.
//
// The finding is returned raw. Whether forge can stand behind it depends on
// which jactionlint answered, and that is the caller's decision rather than a
// property of the lint itself. The error means that jactionlint never judged
// the workflow.
func lintWorkflow(ctx context.Context, workflow, config string) (string, error) {
	return lintWorkflowAt(ctx, ci.WorkflowPath, workflow, config)
}

// lintWorkflowAt is lintWorkflow with the workflow written at rel, so a
// finding names the file it is about.
func lintWorkflowAt(ctx context.Context, rel, workflow, config string) (string, error) {
	content := rel + "\x00" + workflow + "\x00" + config
	return memoValidation("jactionlint", content, func() (string, error) {
		dir, err := os.MkdirTemp("", "forge-actionlint-")
		if err != nil {
			return "", err
		}
		defer func() { _ = os.RemoveAll(dir) }()

		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(workflow), 0o644); err != nil {
			return "", err
		}
		if config != "" {
			if err := os.WriteFile(filepath.Join(dir, ci.ActionlintConfigPath), []byte(config), 0o644); err != nil {
				return "", err
			}
		}
		// jactionlint wants a repo; without one it reports the absence rather
		// than the workflow.
		if _, err := runIn(ctx, dir, "git", "init", "-q"); err != nil {
			return "", err
		}

		// jactionlint prints each finding on one line, then the source line and
		// a caret under it, so the first line is the first finding whole.
		complaint, err := runValidator(ctx, dir, "jactionlint", rel)
		first, _, _ := strings.Cut(complaint, "\n")
		return first, err
	})
}

// actionlintFinding renders a lint finding as the Change a plan shows.
//
// A finding from a jactionlint that is not the pinned one is Unknown rather
// than a blocker. This gate's whole job is to predict what a repo's own
// jactionlint hook will say about one label, and a different binary answers a
// different question — so the honest verdict is that forge could not tell.
// Unknown never moves the exit code, which is what keeps an unpinned local
// install from failing `forge repos check` across the portfolio.
// rejecter names what refused the item: jactionlint itself, or the repo's own
// lint config it read.
func actionlintFinding(ctx context.Context, rejecter, item, finding string, manifest *toolchain.Toolchain) reconcile.Change {
	pinned := strings.TrimPrefix(pinnedActionlint(manifest), "v")
	installed := installedActionlint(ctx)
	if pinned != "" && installed != "" && installed != pinned {
		return reconcile.Change{
			Item:    item,
			Verdict: reconcile.Unknown,
			Repair:  reconcile.NoRepair,
			Detail:  "jactionlint " + installed + ", not the pinned " + pinned + ", rejects " + item + ": " + finding,
		}
	}
	return blocker(item, rejecter+" rejects "+item+": "+finding)
}

func (CI) Diff(_ reconcile.Target, observed reconcile.Observation) ([]reconcile.Change, error) {
	state, ok := observed.(ciState)
	if !ok {
		return nil, fmt.Errorf("ci: unexpected observation %T", observed)
	}
	if !state.applicable {
		return nil, nil
	}

	changes := slices.Concat(state.blockers, state.registryVariable)

	// The lint declaration goes before every workflow that names its labels.
	// reconcile.Apply performs changes in this order, so a run interrupted
	// between two of them has to leave a repo that still builds. A declaration
	// for a label nothing uses is inert; a workflow naming a label nothing
	// declares fails that repo's jactionlint hook on every commit until the
	// declaration lands.
	//
	// A hand-written file is not drift to repair — it is a file forge refuses
	// to touch — so its change is suppressed while the blocker is there, or the
	// plan would promise a write Perform would refuse. Asked per file: a
	// hand-written lint config holds back only a workflow it refuses, and
	// Observe files that as a blocker on the workflow's own path.
	for _, file := range state.files {
		if hasItem(state.blockers, file.rel) {
			continue
		}
		if change, drifted := file.change(); drifted {
			changes = append(changes, change)
		}
	}
	// Not suppressed by a blocker on the same path. The one a hand-written
	// ci.yml draws is about it duplicating jobs, which its pins do not touch.
	// A repin the repo's own lint config refuses is already out of this list.
	for _, file := range state.repinned {
		if change, drifted := file.change(); drifted {
			change.Detail = file.rel + " uses action, tool or runner versions other than the declared ones; expected the declared versions"
			changes = append(changes, change)
		}
	}
	return changes, nil
}

func (c CI) Perform(ctx context.Context, t reconcile.Target, change reconcile.Change) (reconcile.Outcome, error) {
	observed, err := c.Observe(ctx, t)
	if err != nil {
		return reconcile.Outcome{}, err
	}
	state := observed.(ciState)

	for _, repinned := range state.repinned {
		if repinned.rel != change.Item {
			continue
		}
		if repinned.matches() {
			return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
		}
		if err := writeGenerated(t.Repo.Path, repinned); err != nil {
			return reconcile.Outcome{}, err
		}
		return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "repinned " + repinned.rel}, nil
	}

	// The plan names which file this change is for, and Perform re-observes
	// rather than trusting it. Writing whichever file the die happens to hold
	// first would put the workflow at the jactionlint config's path.
	var file generatedFile
	var found bool
	for _, candidate := range state.files {
		if candidate.rel == change.Item {
			file, found = candidate, true
			break
		}
	}
	if !found {
		return reconcile.Outcome{
			Change: change, Status: reconcile.Refused,
			Message: "the ci die writes no " + change.Item,
		}, nil
	}

	if hasItem(state.blockers, file.rel) {
		return reconcile.Outcome{
			Change: change, Status: reconcile.Refused,
			Message: "a hand-written " + file.rel + " appeared since the plan",
		}, nil
	}

	if !file.wanted() {
		return reconcile.Outcome{
			Change: change, Status: reconcile.Refused,
			Message: "the repo stopped wanting " + change.Item + " since the plan",
		}, nil
	}
	if file.matches() {
		return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
	}

	if err := writeGenerated(t.Repo.Path, file); err != nil {
		return reconcile.Outcome{}, err
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "wrote " + file.rel}, nil
}
