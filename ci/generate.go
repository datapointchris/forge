// Package ci generates a baseline validation workflow from per-stack blocks,
// reusing the pre-commit system's block composition and custom-section markers.
//
// One job per declared component, so a repo's separate modules validate in
// parallel and a failure names which one broke. Repos with elaborate pipelines
// (matrix builds, deploys, image publishing) keep those as their own workflow
// files — this one is additive, and callable via workflow_call so a release
// workflow can gate on it.
package ci

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/toolchain"
	"gopkg.in/yaml.v3"
)

// ErrNoJobs is Generate's answer for a repo with no job to run: none of its
// components has a CI block, and it has no pre-commit config of forge's for
// HooksJob to run. That repo is owed no workflow, which is not a failure to
// generate one.
var ErrNoJobs = errors.New("no component has a CI block and the committed pre-commit config names no hook to run: nothing to generate")

// WorkflowPath is where the generated workflow lands. Deliberately not ci.yml:
// ci.yml is the name a hand-written pipeline takes by default, and generating
// over one would destroy work nothing could recover.
const WorkflowPath = ".github/workflows/validate.yml"

// workflowsDir is read, never written apart from WorkflowPath — every other
// workflow in it is per-repo and deliberately not generated.
const workflowsDir = ".github/workflows"

// NodeVersionFile is the file at the repo root the vue setup hands setup-node.
// The ci die refuses to write the workflow where it is missing.
const NodeVersionFile = ".nvmrc"

// projectFiles names, per category, the file in a component's directory that
// its job's first step reads, and fails without.
var projectFiles = map[string]string{
	config.StackGo:     "go.mod",         // setup-go's go-version-file
	config.StackPython: "pyproject.toml", // uv sync
	config.StackRust:   "Cargo.toml",     // cargo build
	config.StackVue:    "package.json",   // npm run build, for a node component too
}

// ProjectFile is the repo-relative path that the component's job reads first,
// or false where its stack's job reads none. The ci die refuses to write the
// workflow where it is missing.
func ProjectFile(component config.Component) (string, bool) {
	name, ok := projectFiles[precommit.StackToCategory(component.Stack)]
	if !ok {
		return "", false
	}
	return filepath.Join(component.Dir, name), true
}

// ActionlintConfigPath is where jactionlint reads the configuration file it
// keeps from actionlint, the project it forks, and the only spelling forge
// writes.
const ActionlintConfigPath = ".github/actionlint.yaml"

// ActionlintConfigAltPath is the other spelling jactionlint accepts. It is
// read, never written: jactionlint prefers ActionlintConfigPath when both are
// present, so a file forge wrote would silently override one a person did.
const ActionlintConfigAltPath = ".github/actionlint.yml"

// ActionlintHookRepo is the pre-commit repo pinning jactionlint. The die that
// predicts what a repo's own jactionlint hook will say resolves the pinned
// version through this, so the prediction and the hook cannot be two different
// binaries without it being reported.
const ActionlintHookRepo = "https://github.com/jdx/jactionlint"

// RunnerLabel is the pool every self-hosted runner is registered with. It names
// the pool rather than the box, so a second runner joining the pool needs no
// generated workflow to change.
const RunnerLabel = "private-ci"

// DockerLabel is carried by every self-hosted runner with a Docker daemon. A
// job that starts a container asks for it, so a runner with no daemon never
// takes that job.
const DockerLabel = "docker"

// poolLabels are the labels a self-hosted runner may carry beside RunnerLabel.
// A repo's declared runner labels must come from here. GitHub holds a job
// whose labels no runner carries in the queue for a day before failing it, and
// says nothing in that time.
var poolLabels = []string{DockerLabel}

// DaemonFreeSetPrefix opens the name of a scale set with no Docker daemon. A
// scale set always carries its own name as a label, so a job naming the set
// reaches it alone, where the pool's labels also match the repo's Docker set.
const DaemonFreeSetPrefix = "ci-runners-"

// Runner is the runs-on value every job in a generated workflow carries.
//
// A named type rather than a bool beside the release gate: two adjacent
// booleans at a call site are swappable, and swapping these two points a public
// repo at a private network.
type Runner string

// SelfHosted is a runner inside a private network. GitHub bills Actions
// minutes for hosted runners only, so a private repo has no other way to run CI
// at all.
//
// Linux and X64 are added by GitHub and are not written here. The self-hosted
// label is, and it is the first token of this value.
const SelfHosted Runner = "[self-hosted, " + RunnerLabel + "]"

// Hosted is GitHub's own image, at the release the declaration pins. Actions is
// unmetered on a public repo, so the minutes it spends cost nothing.
func Hosted(manifest *toolchain.Toolchain) Runner {
	return Runner(manifest.HostedRunner)
}

// RunnerFor picks the runner a repo's generated workflows may name.
//
// Anything not positively declared private takes the hosted image, and the
// direction of that default is the whole safety property. A fork's pull request
// on a public repo runs the fork's own code on whatever runner it lands on, and
// a self-hosted runner sits inside a private network. A repo the registry does
// not describe therefore stays hosted.
//
// labels are the repo's declared runner labels, added to the pool on every
// generated job. They are refused on a repo that is not private, because a
// hosted image carries no custom label and every job would queue. A label no
// self-hosted runner carries is refused for the same reason.
func RunnerFor(private bool, labels []string, manifest *toolchain.Toolchain) (Runner, error) {
	pool, err := poolWith(labels)
	if err != nil {
		return "", err
	}
	if !private {
		if len(labels) > 0 {
			return "", fmt.Errorf("runner labels %s are declared on a repo not declared private; a hosted image carries none of them",
				strings.Join(labels, ", "))
		}
		return Hosted(manifest), nil
	}
	return pool, nil
}

// poolWith is the self-hosted pool with labels beside it, in poolLabels'
// order. A label no self-hosted runner carries is refused.
func poolWith(labels []string) (Runner, error) {
	for _, label := range labels {
		if !slices.Contains(poolLabels, label) {
			return "", fmt.Errorf("runner label %q is carried by no self-hosted runner; expected one of %s",
				label, strings.Join(poolLabels, ", "))
		}
	}
	names := []string{"self-hosted", RunnerLabel}
	for _, label := range poolLabels {
		if slices.Contains(labels, label) {
			names = append(names, label)
		}
	}
	return Runner("[" + strings.Join(names, ", ") + "]"), nil
}

// Runners says where each kind of generated job runs. The hooks job starts no
// container even where a component's job does, so it can take a set with no
// daemon. So can each component whose tests start none.
type Runners struct {
	Jobs  Runner
	Hooks Runner
	// Components is the runner of each component that declares runner labels,
	// by JobName. Every other component's jobs take Jobs.
	Components map[string]Runner
	// ReleaseRepo names the repo whose -release scale sets take its runs on
	// main, "" where it keeps none. Where set, each generated job asks for its
	// release set on main and its own runner everywhere else.
	ReleaseRepo string
	// DockerReleaseSet names the repo's Docker release set in place of
	// docker-ci-runners-<repo>-release, "" where that name stands. ARC refuses a
	// scale set name past 45 characters, which a long repo name reaches.
	DockerReleaseSet string
}

// DockerSetPrefix opens the name of a scale set whose runners carry a Docker
// daemon.
const DockerSetPrefix = "docker-" + DaemonFreeSetPrefix

// ReleaseSetSuffix closes the name of a scale set that takes only runs on main.
// It carries self-hosted and its own name, and no RunnerLabel, so no pull
// request's job matches it.
const ReleaseSetSuffix = "-release"

// WithReleaseSets sends each generated job's runs on main to repo's -release
// sets, its Docker one named dockerSet where that is not "". A hosted image
// has no such set, so it is refused off the self-hosted pool.
func (r Runners) WithReleaseSets(repo, dockerSet string) (Runners, error) {
	if repo == "" {
		if dockerSet != "" {
			return Runners{}, fmt.Errorf("a Docker release runner set, %s, is declared on a repo that keeps no release runner sets", dockerSet)
		}
		return r, nil
	}
	if !r.Jobs.IsSelfHosted() {
		return Runners{}, fmt.Errorf("release runner sets are declared on %s, a repo not declared private; a hosted image has no scale set", repo)
	}
	r.ReleaseRepo = repo
	r.DockerReleaseSet = dockerSet
	return r, nil
}

// WithComponentLabels sends the jobs of each component declaring runner labels
// to the pool with those labels, and leaves every other job where it is. repo
// names the registry row in each refusal.
//
// The pool's labels alone also match the repo's Docker set, so a component
// label needs every other job already on a daemon-free set, which the repo's
// runner set names. The repo's own runner labels already reach every job, so a
// component's labels beside them are refused as well.
func (r Runners) WithComponentLabels(repo string, components []config.Component) (Runners, error) {
	for _, component := range components {
		if len(component.RunnerLabels) == 0 {
			continue
		}
		named := fmt.Sprintf("%s declares runner_labels %s on its %s component", repo,
			strings.Join(component.RunnerLabels, ", "), JobName(component))
		if !r.Jobs.IsSelfHosted() {
			return Runners{}, fmt.Errorf("%s and is not declared private; a hosted image carries none of them", named)
		}
		own, err := poolWith(component.RunnerLabels)
		if err != nil {
			return Runners{}, fmt.Errorf("%s: %w", named, err)
		}
		jobs := r.Jobs.labels()
		switch {
		case slices.ContainsFunc(jobs, func(label string) bool { return slices.Contains(poolLabels, label) }):
			return Runners{}, fmt.Errorf("%s beside the repo's own runner_labels, which already reach every job; expected the labels on the component alone, with runner_set naming the repo's daemon-free set", named)
		case !slices.ContainsFunc(jobs, func(label string) bool { return strings.HasPrefix(label, DaemonFreeSetPrefix) }):
			return Runners{}, fmt.Errorf("%s and no runner_set to send its other jobs to; expected runner_set naming the repo's daemon-free set, such as %s%s", named, DaemonFreeSetPrefix, repo)
		}
		r.Components = maps.Clone(r.Components)
		if r.Components == nil {
			r.Components = map[string]Runner{}
		}
		r.Components[JobName(component)] = own
	}
	return r, nil
}

// ForComponent is the runner a component's generated jobs take: its own where
// WithComponentLabels chose one, and Jobs otherwise.
func (r Runners) ForComponent(component config.Component) Runner {
	if own, ok := r.Components[JobName(component)]; ok {
		return own
	}
	return r.Jobs
}

// ReleaseSetLabels names the repo's two release sets, for actionlint.yaml, and
// none where it keeps no release sets.
func (r Runners) ReleaseSetLabels() []string {
	if r.ReleaseRepo == "" {
		return nil
	}
	return []string{DaemonFreeSetPrefix + r.ReleaseRepo + ReleaseSetSuffix, r.dockerReleaseSet()}
}

func (r Runners) dockerReleaseSet() string {
	if r.DockerReleaseSet != "" {
		return r.DockerReleaseSet
	}
	return DockerSetPrefix + r.ReleaseRepo + ReleaseSetSuffix
}

// releaseSet is the runner own's runs on main take: the release twin of the
// scale set own names, the repo's Docker release set where own asks for the
// Docker label, and its daemon-free release set otherwise.
func (r Runners) releaseSet(own Runner) Runner {
	set := DaemonFreeSetPrefix + r.ReleaseRepo + ReleaseSetSuffix
	for _, label := range own.labels() {
		switch {
		case strings.HasPrefix(label, DaemonFreeSetPrefix):
			set = label + ReleaseSetSuffix
		case label == DockerLabel:
			set = r.dockerReleaseSet()
		}
	}
	return Runner("[self-hosted, " + set + "]")
}

// labels is the pool runner's labels, and none for a hosted image.
func (r Runner) labels() []string {
	inner, ok := strings.CutPrefix(string(r), "[")
	if !ok {
		return nil
	}
	labels := strings.Split(strings.TrimSuffix(inner, "]"), ",")
	for i := range labels {
		labels[i] = strings.TrimSpace(labels[i])
	}
	return labels
}

// runsOn is what a generated job's runs-on says: its own runner, or, where the
// repo keeps release sets, its release set on main and its own runner
// everywhere else.
func (r Runners) runsOn(own Runner) Runner {
	if r.ReleaseRepo == "" {
		return own
	}
	return Runner(fmt.Sprintf("${{ github.ref == 'refs/heads/main' && fromJSON('%s') || fromJSON('%s') }}",
		r.releaseSet(own).JSON(), own.JSON()))
}

// overridableRE matches the runs-on runsOn writes, capturing the job's own
// runner as JSON.
var overridableRE = regexp.MustCompile(`^\$\{\{ github\.ref == 'refs/heads/main' && fromJSON\('[^']+'\) \|\| fromJSON\('(.+)'\) \}\}$`)

// ownRunner is the runner a runs-on falls back to when it is the one runsOn
// writes, and false for any other value.
func ownRunner(value string) (Runner, bool) {
	match := overridableRE.FindStringSubmatch(value)
	if match == nil {
		return "", false
	}
	var labels []string
	if err := json.Unmarshal([]byte(match[1]), &labels); err != nil {
		return "", false
	}
	return Runner("[" + strings.Join(labels, ", ") + "]"), true
}

// JSON is the runner as GitHub's fromJSON reads it: a list of labels for the
// pool, a string for a hosted image.
func (r Runner) JSON() string {
	value := any(string(r))
	if inner, ok := strings.CutPrefix(string(r), "["); ok {
		labels := strings.Split(strings.TrimSuffix(inner, "]"), ",")
		for i := range labels {
			labels[i] = strings.TrimSpace(labels[i])
		}
		value = labels
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// Everywhere puts every generated job on one runner.
func Everywhere(runner Runner) Runners {
	return Runners{Jobs: runner, Hooks: runner}
}

// RunnersFor picks the runners a repo's generated workflows may name:
// RunnerFor's for every job, or the daemon-free scale set jobsSet names, and
// for the hooks job the set hooksSet names, where it names one. A set is
// refused off the pool, because a hosted image carries no such label and the
// job would queue for a day. jobsSet is refused beside labels, because a
// daemon-free set carries none of them.
func RunnersFor(private bool, labels []string, jobsSet, hooksSet string, manifest *toolchain.Toolchain) (Runners, error) {
	runner, err := RunnerFor(private, labels, manifest)
	if err != nil {
		return Runners{}, err
	}
	if jobsSet != "" {
		if len(labels) > 0 {
			return Runners{}, fmt.Errorf("runner set %q is declared beside runner labels %s; a daemon-free set carries none of them",
				jobsSet, strings.Join(labels, ", "))
		}
		if runner, err = onSet(runner, "runner set", jobsSet); err != nil {
			return Runners{}, err
		}
	}
	if hooksSet == "" {
		return Everywhere(runner), nil
	}
	hooks, err := onSet(runner, "hooks runner set", hooksSet)
	if err != nil {
		return Runners{}, err
	}
	return Runners{Jobs: runner, Hooks: hooks}, nil
}

// onSet is the runner naming one daemon-free scale set, which only a job
// already on the self-hosted pool may take.
func onSet(pool Runner, field, set string) (Runner, error) {
	if !pool.IsSelfHosted() {
		return "", fmt.Errorf("%s %q is declared on a repo not declared private; a hosted image carries no scale set's name", field, set)
	}
	if !strings.HasPrefix(set, DaemonFreeSetPrefix) {
		return "", fmt.Errorf("%s %q names no daemon-free scale set; expected %s<repo>", field, set, DaemonFreeSetPrefix)
	}
	return Runner("[self-hosted, " + RunnerLabel + ", " + set + "]"), nil
}

// IsSelfHosted reports whether this runner is the self-hosted pool, with or
// without labels beside it.
func (r Runner) IsSelfHosted() bool {
	return onThePool(string(r))
}

// onThePool reports whether a runs-on value names the self-hosted pool, with
// any of the labels its runners carry. A job asking for one of them reaches a
// runner, whatever the repo's generated jobs ask for.
func onThePool(value string) bool {
	inner, ok := strings.CutPrefix(value, "[")
	if !ok {
		return false
	}
	inner, ok = strings.CutSuffix(inner, "]")
	if !ok {
		return false
	}
	labels := strings.Split(inner, ",")
	for i := range labels {
		labels[i] = strings.TrimSpace(labels[i])
	}
	if len(labels) < 2 || labels[0] != "self-hosted" || labels[1] != RunnerLabel {
		return false
	}
	for _, label := range labels[2:] {
		if !slices.Contains(poolLabels, label) && !strings.HasPrefix(label, DaemonFreeSetPrefix) {
			return false
		}
	}
	return true
}

// ActionlintConfig declares to jactionlint the runner labels it cannot
// discover.
//
// jactionlint knows the hosted images that existed at its release, so a pinned
// image newer than the pinned jactionlint is reported as an unknown label. The
// self-hosted pool is on no list at all. Either one fails the repo's
// jactionlint hook on the next commit.
//
// The pool is declared only where the repo takes the self-hosted runner.
// jactionlint 1 then refuses a public repo's hand-written job asking for the
// pool. jactionlint 2 accepts it, because a public repo's list stays loose. So
// the ci die reports that job itself, through SelfHostedJobs.
//
// A private repo gets every label the pool's runners carry, whatever its
// generated jobs ask for. A hand-written job starting a container asks for
// DockerLabel in a repo whose generated jobs need no daemon. It also gets every
// label of the manifest's runner label vocabulary, so a hand-written job may
// ask for any of them. extra are the labels only this repo's jobs name: the
// scale set its hooks job takes and the runner its release keeps, each "" where
// it names none.
//
// A private repo's labels are strict, and self-hosted is listed with them.
// jactionlint 2 accepts any label beside self-hosted unless the list is
// strict, so a typo there would queue its job for a day with no runner to take
// it. Strict refuses every label off the list, so a public repo stays loose:
// its hand-written jobs name macOS images and matrix values forge does not
// know.
//
// profile is jactionlint 2's correctness profile, which leaves out its security
// rules. It sits here rather than on the hook, because jactionlint 1 refuses
// the flag and ignores the key. The die lints with this config too, so the
// die and the hook both take the profile from it.
func ActionlintConfig(manifest *toolchain.Toolchain, runner Runner, extra ...string) string {
	strict := ""
	labels := "    - " + manifest.HostedRunner + "\n"
	if runner.IsSelfHosted() {
		strict = "  strict-labels: true\n"
		var written []string
		for _, label := range slices.Concat([]string{"self-hosted", RunnerLabel}, poolLabels, manifest.SelfHostedLabels, extra) {
			if label != "" && !slices.Contains(written, label) {
				written = append(written, label)
				labels += "    - " + label + "\n"
			}
		}
	}
	return fmt.Sprintf(`%s
profile: correctness

# Labels jactionlint cannot discover. Its list of GitHub's hosted images is the
# one its release shipped with, and a self-hosted runner's labels are on no
# list. Without this every runs-on naming one is reported as a typo and the
# jactionlint hook fails.
self-hosted-runner:
%s  labels:
%s`, toolchain.StampFor(manifest.Version), strict, labels)
}

// releaseGateRef matches a reusable-workflow call naming this workflow, the
// shape a release uses to gate on it:
//
//	validate:
//	  uses: ./.github/workflows/validate.yml
var releaseGateRef = regexp.MustCompile(`uses:\s*\./` + regexp.QuoteMeta(WorkflowPath))

// ReleaseGating says whether a release workflow already runs this one as a job.
//
// A named type for the same reason Runner is one. The two sit adjacent in
// Generate's signature, and a call site reading `nil, false, SelfHosted` puts a
// bare literal beside a self-naming constant — where the literal decides
// whether main is validated at all.
type ReleaseGating bool

const (
	// Gated means a release workflow calls this one, so emitting push here
	// would run every job twice for one commit.
	Gated ReleaseGating = true
	// Ungated means nothing else covers main, so this workflow needs push or it
	// validates almost nothing.
	Ungated ReleaseGating = false
)

// ReleaseGatesOnValidate reports whether any of the repo's other workflows runs
// this one as a job.
//
// Every workflow is scanned rather than release.yml alone, because the gating
// workflow is named for the artifact it ships. A repo releasing a nested CLI
// gates from release-cli.yml, so matching release.yml alone missed every one of
// them and they each ran the full suite twice per push for a month.
//
// Detected rather than declared, which is the opposite of how components work.
// A registry flag would be a second place to remember, and the failure it
// guards against is precisely a thing nobody remembers: add a release gate,
// forget the flag, and the duplicate run comes back silently. Reading the files
// cannot drift from the files.
//
// Every unknown answers false, which reproduces the old behavior — an extra
// run, never a missing one.
//
// Takes the repo root rather than reading the working directory: the dies walk
// many repos in one process, where a relative path answers about whichever repo
// the process happens to be standing in.
func ReleaseGatesOnValidate(root string) ReleaseGating {
	if gated, _ := handWrittenWorkflowsMatch(root, releaseGateRef); gated {
		return Gated
	}
	return Ungated
}

// goSemanticReleaseRef matches a step or job invoking go-semantic-release, by its
// action or by the shared reusable workflow. Matching `uses:` is what tells an
// invocation from a comment explaining why a repo does not use it.
var goSemanticReleaseRef = regexp.MustCompile(`uses:\s*\S*go-semantic-release(/action|\.yml)@`)

// InvokesGoSemanticRelease reports whether a workflow cuts the repo's releases
// with go-semantic-release, whose analyzer majors a release on a marker in any
// commit message.
//
// A workflow it cannot read answers true, the opposite of ReleaseGatesOnValidate.
// What it gates is a hook refusing that marker: a spurious one refuses a commit,
// and a missing one lets the marker through to a Go module, where a major
// strands every install.
func InvokesGoSemanticRelease(root string) bool {
	invokes, err := handWrittenWorkflowsMatch(root, goSemanticReleaseRef)
	return invokes || err != nil
}

// handWrittenWorkflowsMatch reports whether any workflow but the generated one
// matches ref, with the first error reading one. A repo with no workflows
// directory has none to read, which is no error.
//
// The generated workflow is skipped so a documentation example inside its own
// comments cannot match.
func handWrittenWorkflowsMatch(root string, ref *regexp.Regexp) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(root, workflowsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	var unread error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if ext := filepath.Ext(name); ext != ".yml" && ext != ".yaml" {
			continue
		}
		if filepath.Join(workflowsDir, name) == WorkflowPath {
			continue
		}

		data, err := os.ReadFile(filepath.Join(root, workflowsDir, name))
		if err != nil {
			if unread == nil {
				unread = err
			}
			continue
		}
		if ref.Match(data) {
			return true, nil
		}
	}
	return false, unread
}

// Generate composes the workflow from the repo's declared components.
//
// Each component becomes its own job with a working-directory, because a repo
// can hold several of the same stack in different places — an api/ and a cli/
// that are both Go modules, deliberately isolated. One serial job would hide
// which one failed and force them to share a setup step.
//
// A stack job runs only what no hook runs, such as a whole test suite or an
// advisory scan. preCommitConfig is the repo's committed pre-commit config, or
// "" where forge maintains none, and HooksJob runs its hooks.
//
// A stack's setup block puts on PATH what its hooks call, so it opens both the
// stack's own job and HooksJob. A stack with no checks of its own gets no job.
//
// pythonFloors is PythonFloors for the repo. The workflow's UV_PYTHON is the
// highest of them, so a custom section's job runs on a Python every component
// admits. A python job whose own floor is lower runs on that one.
func Generate(
	blocksFS fs.FS,
	manifest *toolchain.Toolchain,
	components []config.Component,
	preCommitConfig string,
	customSections map[string]string,
	releaseGated ReleaseGating,
	pythonFloors map[string]string,
	runners Runners,
) (string, error) {
	if err := config.TerraformCLIError(components); err != nil {
		return "", err
	}
	checkout, err := loadBlock(blocksFS, "checkout")
	if err != nil {
		return "", err
	}
	shared := stripDescription(checkout)

	var lines []string
	lines = append(
		lines,
		manifest.Stamp(),
		"name: CI",
		"",
		"# A pull request's run tests the pull request merged into its base. Its",
		"# title records that merge, whose tree the "+AlreadyPassedJob+" job compares",
		"# with a pushed tree. Every other run takes GitHub's default title.",
		"run-name: "+testedCommitTitle,
		"",
		"on:",
	)

	// Development here is trunk-based: work lands on main directly and there are
	// rarely pull requests, so pull_request alone validates almost nothing. A
	// repo with no release pipeline therefore needs push, or the workflow exists
	// and never runs.
	//
	// Where a release does gate on this, push is the *duplicate* rather than the
	// safety net: release.yml fires on the same push and calls this workflow, so
	// emitting push here runs every job twice for one commit. That went unnoticed
	// across fourteen repos because both runs are green — the cost is only ever a
	// confusing history. workflow_call still covers main, so nothing is lost.
	if releaseGated == Ungated {
		lines = append(lines,
			"  push:",
			"    branches: [main]",
		)
	}

	// ready_for_review is the event that starts a draft's one tested run, since
	// DraftGuard skips every job of a draft's own events.
	lines = append(lines,
		"  pull_request:",
		"    types: [opened, synchronize, reopened, ready_for_review]",
		"  workflow_call:",
		"",
	)
	lines = append(lines, concurrencyFor(ownPullRequestRun)...)
	lines = append(
		lines,
		"",
		"# The workflow's token reads the repo and writes nothing. A job that needs",
		"# more declares it: each cancel-run-after job holds actions: write alone, for",
		"# the one request that cancels the run. A workflow that calls this one grants",
		"# that scope to the calling job, as GrantValidateCallers writes.",
		"permissions:",
	)
	lines = append(lines, permissionLines(workflowScopes, "  ", false)...)
	lines = append(lines, "")
	highest := highestFloor(pythonFloors)
	if highest != "" {
		lines = append(lines,
			"# uv runs on this Python rather than whatever the runner happens to",
			"# have. It is the highest requires-python floor among the components.",
			"env:",
			fmt.Sprintf("  UV_PYTHON: %q", highest),
			"",
		)
	}
	lines = append(lines, "jobs:")

	keys := ""
	if !runners.Jobs.IsSelfHosted() || !runners.Hooks.IsSelfHosted() {
		keys = hostedCacheKeyFiles
	}
	passed, err := alreadyPassedLines(blocksFS, manifest, string(runners.runsOn(runners.Hooks)), filepath.Base(WorkflowPath), "'"+keys+"'")
	if err != nil {
		return "", err
	}
	lines = append(lines, passed...)

	jobs := 0
	var hookSetups, jobCategories []string
	hookGoModules := goModules(components)
	for _, component := range components {
		// By the category that lints the stack, as its pre-commit hooks are: a
		// node component carries the vue block's hooks, and needs node for them.
		category := precommit.StackToCategory(component.Stack)
		terraformBinary, err := component.TerraformBinary()
		if err != nil {
			return "", err
		}
		setup, err := loadBlock(blocksFS, setupBlockFor(category, terraformBinary))
		if err != nil {
			return "", err
		}
		checks, err := loadBlock(blocksFS, category)
		if err != nil {
			return "", err
		}
		checks = withTerraformBinary(checks, terraformBinary)
		// Rendered for its directory here, because the hooks job carries one
		// for every component and has no directory of its own. Two components
		// rendering the same setup need it once.
		if setup != "" {
			rendered := applyGoCache(fillDir(stripDescription(setup), pathOf(component.Dir)), component.Dir, hookGoModules, runners.Hooks)
			if !slices.Contains(hookSetups, rendered) {
				hookSetups = append(hookSetups, rendered)
			}
		}
		// A stack whose every check is a hook, such as shell, leaves them all to
		// the hooks job. So does a declared stack with no CI block, such as
		// docker, which keeps the map free to declare more than CI builds. Its
		// checks run in the hooks job, so runner labels on it would reach no job.
		if checks == "" {
			if len(component.RunnerLabels) > 0 {
				return "", fmt.Errorf("runner_labels %s are declared on the %s component, whose checks run in the hooks job; expected them on a component with a job of its own",
					strings.Join(component.RunnerLabels, ", "), JobName(component))
			}
			continue
		}
		jobs++
		jobCategories = append(jobCategories, category)
		own := runners.ForComponent(component)
		setupSteps := applyGoCache(stripDescription(setup), component.Dir, []string{component.Dir}, own)
		job := workflowJob{name: JobName(component), title: jobTitle(blockTitle(checks), pathOf(component.Dir)), dir: component.Dir, checkout: shared, block: joinSteps(setupSteps, stripDescription(checks))}
		if floor, ok := pythonFloors[component.Dir]; ok && category == config.StackPython && floor != highest {
			job.uvPython = floor
		}
		lines = append(lines, job.render(manifest, customSections, own, runners)...)

		if category != config.StackPython {
			continue
		}
		floors, err := loadBlock(blocksFS, pythonFloorsBlock)
		if err != nil {
			return "", err
		}
		if floors == "" {
			return "", fmt.Errorf("no %s block to test %s at its dependency floors in", pythonFloorsBlock, job.name)
		}
		jobs++
		floorsJob := workflowJob{
			name:     FloorsJobName(component),
			title:    jobTitle(blockTitle(floors), pathOf(component.Dir)),
			dir:      component.Dir,
			checkout: shared,
			repeated: repeatedSection(customSections["before:"+job.name]),
			block:    stripDescription(floors),
			uvPython: job.uvPython,
		}
		lines = append(lines, floorsJob.render(manifest, customSections, own, runners)...)
	}

	hooks := slices.DeleteFunc(HooksToRun(preCommitConfig), func(id string) bool {
		return slices.ContainsFunc(jobCategories, func(category string) bool {
			return slices.Contains(runInFullByStackJob[category], id)
		})
	})
	if len(hooks) > 0 {
		block, err := loadBlock(blocksFS, HooksJob)
		if err != nil {
			return "", err
		}
		if block == "" {
			return "", fmt.Errorf("no %s block to run %s in", HooksJob, strings.Join(hooks, ", "))
		}
		hookSteps, err := applyHooks(applyForgeFiles(stripDescription(block)), hooks)
		if err != nil {
			return "", err
		}
		jobs++
		steps := append(slices.Clone(hookSetups), hookSteps)
		job := workflowJob{name: HooksJob, title: blockTitle(block), checkout: shared, block: joinSteps(steps...)}
		lines = append(lines, job.render(manifest, customSections, runners.Hooks, runners)...)
	}

	if jobs == 0 {
		return "", ErrNoJobs
	}

	// The gate starts no container, so it takes the hooks job's runner, which
	// may be a set with no daemon.
	gate, err := loadBlock(blocksFS, AddedFindingsJob)
	if err != nil {
		return "", err
	}
	if gate != "" {
		job := workflowJob{name: AddedFindingsJob, title: blockTitle(gate), checkout: shared, block: stripDescription(gate)}
		lines = append(lines, job.render(manifest, customSections, runners.Hooks, runners)...)
	}

	// A custom section is the repo's own apart from its pins, which a version
	// bump would otherwise leave behind in every one naming a declared action,
	// and its jobs' guard, without which a draft or a passed tree runs them.
	if section, ok := customSections["after:all"]; ok {
		lines = append(lines, "", guardCustomJobs(manifest.ApplyWorkflowPins(section)))
	}

	lines = append(lines, "")
	workflow := strings.Join(lines, "\n")
	if missing := toolchain.Unpinned(workflow); len(missing) > 0 {
		return "", fmt.Errorf("the versions file pins nothing for %s", strings.Join(missing, ", "))
	}
	if fresh := toolchain.FreshResolves(workflow); len(fresh) > 0 {
		return "", fmt.Errorf("fetched at no release, so every run takes the newest: %s", strings.Join(fresh, ", "))
	}
	return workflow, nil
}

// ForeignRunners names every job in a generated workflow whose runs-on is not
// the runner the repo was generated for.
//
// The generator writes one runner into every job it emits, so a different value
// can only have come from a custom section, which regeneration preserves as
// written apart from its pins.
//
// That job is invisible on a private repo. GitHub refuses a hosted job before
// any step runs, so it reports zero steps and no failing step, while the rest
// of the workflow is green. A provisioning suite sat in exactly that state,
// and it gated what reaches every container's authorized_keys.
//
// On the self-hosted runner, a job asking for the pool with any labels its
// runners carry is not foreign. A custom section starting a container asks
// for DockerLabel where the generated jobs do not.
func ForeignRunners(workflow string, runner Runner) []string {
	var (
		foreign []string
		job     string
	)
	for _, line := range strings.Split(workflow, "\n") {
		if match := precommit.JobHeader.FindStringSubmatch(line); match != nil {
			job = match[1]
			continue
		}
		value, ok := strings.CutPrefix(line, "    runs-on: ")
		value = strings.TrimSpace(value)
		if own, overridable := ownRunner(value); overridable {
			value = string(own)
		}
		if !ok || value == string(runner) || (runner.IsSelfHosted() && onThePool(value)) {
			continue
		}
		if job == "" {
			job = "(unnamed job)"
		}
		foreign = append(foreign, job+" on "+value)
	}
	return foreign
}

// SelfHostedJobs names each job in a workflow whose runs-on asks for a
// self-hosted runner, sorted. In a public repo, a fork's pull request would run
// such a job inside the private network. jactionlint 2 accepts the job, so the
// ci die reports it from here. A runs-on built from an expression is not read,
// because its value is known only when the run starts.
func SelfHostedJobs(workflow string) []string {
	var doc struct {
		Jobs map[string]struct {
			RunsOn yaml.Node `yaml:"runs-on"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &doc); err != nil {
		return nil
	}
	var named []string
	for id, job := range doc.Jobs {
		if asksForSelfHosted(&job.RunsOn) {
			named = append(named, id)
		}
	}
	slices.Sort(named)
	return named
}

// asksForSelfHosted reports whether a runs-on value, as a label, a list of
// labels or a group's labels, names a label that only a self-hosted runner
// carries.
func asksForSelfHosted(node *yaml.Node) bool {
	switch node.Kind {
	case yaml.ScalarNode:
		label := node.Value
		return label == "self-hosted" || label == RunnerLabel || slices.Contains(poolLabels, label) ||
			strings.HasPrefix(label, DaemonFreeSetPrefix)
	case yaml.SequenceNode:
		return slices.ContainsFunc(node.Content, asksForSelfHosted)
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == "labels" && asksForSelfHosted(node.Content[i+1]) {
				return true
			}
		}
	}
	return false
}

// OrphanedSections names each custom section keyed to a job the workflow does
// not have, sorted. Generate renders a section beside its job, so one whose job
// is gone would be dropped by the next regeneration, with nothing said.
func OrphanedSections(customSections map[string]string, workflow string) []string {
	jobs := make(map[string]bool)
	for _, line := range strings.Split(workflow, "\n") {
		if match := precommit.JobHeader.FindStringSubmatch(line); match != nil {
			jobs[match[1]] = true
		}
	}
	var orphaned []string
	for key := range customSections {
		if _, job, _ := strings.Cut(key, ":"); job != "all" && !jobs[job] {
			orphaned = append(orphaned, key)
		}
	}
	slices.Sort(orphaned)
	return orphaned
}

// workflowJob is one job's worth of workflow: the shared checkout, then a
// block's steps, each without the description line its file opens with.
type workflowJob struct {
	name string
	// title is the job's name in the run's listing, where name is its id.
	title    string
	dir      string
	checkout string
	block    string
	// uvPython overrides the workflow's UV_PYTHON, for a component whose
	// floor is below the highest.
	uvPython string
	// repeated is another job's before: section, run after checkout. It
	// carries no marker, so extraction reads only the original.
	repeated string
}

// render is the job's lines, custom sections included. runner is the job's own
// runner, and runs-on carries runners.runsOn of it.
func (j workflowJob) render(manifest *toolchain.Toolchain, customSections map[string]string, runner Runner, runners Runners) []string {
	lines := []string{"", fmt.Sprintf("  %s:", j.name)}
	if j.title != "" {
		lines = append(lines, fmt.Sprintf("    name: %q", j.title))
	}
	lines = append(lines, "    if: "+jobGuard(nil, ""), "    needs: "+AlreadyPassedJob)
	lines = append(lines, fmt.Sprintf("    runs-on: %s", runners.runsOn(runner)))
	if j.dir != "" && j.dir != "." {
		lines = append(lines, "    defaults:", "      run:", fmt.Sprintf("        working-directory: %s", j.dir))
	}
	if j.uvPython != "" {
		lines = append(lines, "    env:", fmt.Sprintf("      UV_PYTHON: %q", j.uvPython))
	}
	lines = append(lines, "    steps:")

	// Checkout comes first, then before:<job>. "Before" means before the job's
	// own steps, not before the repo exists: a repo can decrypt its test
	// secrets out of secrets/ in one of these, which cannot work against a
	// workspace that has not been checked out. Nothing has wanted to run ahead
	// of checkout.
	lines = append(lines, "", fillDir(indentComment(manifest.ApplyAll(j.checkout)), pathOf(j.dir)))
	if j.repeated != "" {
		lines = append(lines, "", manifest.ApplyWorkflowPins(j.repeated))
	}
	if section, ok := customSections["before:"+j.name]; ok {
		lines = append(lines, "", manifest.ApplyWorkflowPins(section))
	}
	lines = append(lines, "", fmt.Sprintf("      # generated:%s", j.name), fillDir(indentComment(manifest.ApplyAll(j.block)), pathOf(j.dir)))
	if section, ok := customSections["after:"+j.name]; ok {
		lines = append(lines, "", manifest.ApplyWorkflowPins(section))
	}
	return append(lines, cancelJobLines(j.name, string(runners.runsOn(runners.Hooks)))...)
}

// alreadyPassedLines is AlreadyPassedJob's lines. It starts no container, so it
// takes the hooks job's runner, which runsOn names. It reads GitHub's API
// alone, so it checks nothing out, and its token writes nothing. No job cancels
// the run after it, because in a release the run is the release.
//
// workflowFile names the workflow whose passed pull request runs can vouch for
// a tree. It is this file's own name in a repository's validate.yml, and the
// caller's in the shared workflow.
//
// cacheKeyFiles is the step's CACHE_KEY_FILES value as YAML writes it. Where a
// job runs on a hosted image, it is hostedCacheKeyFiles in single quotes.
// Where none does, it is an empty single-quoted string. Otherwise it is an
// expression choosing between them.
func alreadyPassedLines(blocksFS fs.FS, manifest *toolchain.Toolchain, runsOn, workflowFile, cacheKeyFiles string) ([]string, error) {
	block, err := loadBlock(blocksFS, AlreadyPassedJob)
	if err != nil {
		return nil, err
	}
	if block == "" {
		return nil, fmt.Errorf("no %s block, which every other job needs", AlreadyPassedJob)
	}
	title := blockTitle(block)
	steps := strings.NewReplacer(
		"{{title}}", title,
		"{{workflowfile}}", workflowFile,
		"{{cachekeyfiles}}", cacheKeyFiles,
		"{{canceljobs}}", cancelJobTitlePrefix,
	).Replace(stripDescription(block))
	lines := []string{
		"",
		fmt.Sprintf("  %s:", AlreadyPassedJob),
		fmt.Sprintf("    name: %q", title),
		"    if: " + alreadyPassedRuns,
		"    runs-on: " + runsOn,
		"    timeout-minutes: 5",
		"    permissions:",
		"      # The find step lists this workflow's earlier runs and their jobs.",
	}
	lines = append(lines, permissionLines(validateScopes, "      ", true)...)
	return append(lines,
		"    outputs:",
		"      passed: ${{ steps.find.outputs.passed }}",
		"    steps:",
		"",
		indentComment(manifest.ApplyAll(steps)),
	), nil
}

// testedCommitTitle is the workflow's run-name. On a pull request's run it is
// the pull request's title and the merge commit the run checks out, which the
// runs API returns as display_title. The already-passed block's find step
// reads the commit back from the title's end. Anywhere else it is empty, and
// GitHub titles the run as it would with no run-name.
const testedCommitTitle = "${{ github.event_name == 'pull_request' && format('{0} (tests {1})', github.event.pull_request.title, github.sha) || '' }}"

// hostedCacheKeyFiles matches a changed file's path where a cache that a
// hosted runner saves is keyed on that file. Those caches are pre-commit's,
// keyed on its config, setup-go's on go.sum, setup-node's on
// package-lock.json, and setup-uv's on its default cache-dependency-glob. A
// pull request's run saves its caches under its own ref, which no other pull
// request restores from. So a push that changes one of these files runs every
// job, and its run saves the new key on the default branch. A self-hosted
// runner keeps these caches on its own disk, so there every push may skip.
const hostedCacheKeyFiles = `(^|/)(\.pre-commit-config\.yaml|go\.sum|package-lock\.json|uv\.lock|pyproject\.toml|[^/]*(requirements|constraints)[^/]*\.(txt|in)|[^/]*\.py\.lock)$`

// CancelJobPrefix opens the id of the job that cancels a run once the job it is
// named after fails.
const CancelJobPrefix = "cancel-run-after-"

// cancelJobTitlePrefix opens every cancel job's name in the run's listing. The
// already-passed block's find step leaves out each job whose name opens with
// it, because a cancel job concludes skipped in a run that passed.
const cancelJobTitlePrefix = "Cancel the run when "

// cancelJobLines is the job that cancels the rest of a run once job fails.
// GitHub cancels the other jobs of a run only inside one matrix, so without it
// a failed job leaves its siblings holding runners until they finish. It is a
// job of its own, one per job, so that actions: write sits beside no code but
// its one request: the job it follows runs a repo's hooks, tests and install
// scripts. One job needing every other would start only once all of them
// ended. It starts no container, so it takes the hooks job's runner. In a
// called workflow the run id is the caller's, so a release ends before any job
// that waits on this one starts. A job's failure() also holds once any ancestor
// fails, and already-passed is every job's ancestor, so the condition names the
// one job's own result. Every release workflow's tagging job waits on
// validate, so no tag is left without its release. GitHub then concludes the
// run as canceled. fleet's CI reader counts a canceled run that holds a failed
// job as failed.
func cancelJobLines(job, runsOn string) []string {
	lines := []string{
		"",
		fmt.Sprintf("  %s%s:", CancelJobPrefix, job),
		fmt.Sprintf("    name: %q", cancelJobTitlePrefix+job+" fails"),
		fmt.Sprintf("    if: ${{ failure() && needs.%s.result == 'failure' }}", job),
		"    needs: " + job,
		"    runs-on: " + runsOn,
		"    timeout-minutes: 2",
		"    permissions:",
		"      # The cancel request below is the one call any job makes with it.",
	}
	lines = append(lines, permissionLines(cancelJobScopes, "      ", false)...)
	return append(lines,
		"    steps:",
		"      - name: Cancel the rest of this run",
		"        env:",
		"          GH_TOKEN: ${{ github.token }}",
		"        run: >-",
		"          curl -fsS -X POST",
		`          -H "Authorization: Bearer $GH_TOKEN"`,
		`          -H "Accept: application/vnd.github+json"`,
		`          "$GITHUB_API_URL/repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/cancel"`,
	)
}

// HooksJob names the job running the repo's pre-commit hooks, and the block it
// is built from.
const HooksJob = "hooks"

// SetupSuffix names a stack's setup block after its category: go-setup is the
// go stack's.
const SetupSuffix = "-setup"

// openTofuSetup names the block that installs OpenTofu, which a terraform
// component declaring terraform_cli as tofu takes in place of terraform-setup.
const openTofuSetup = "opentofu" + SetupSuffix

// terraformCommandRE matches a step's name or run line that opens on the
// terraform binary.
var terraformCommandRE = regexp.MustCompile(`(?m)^(\s+(?:- )?(?:name|run): )terraform\b`)

// withTerraformBinary runs each terraform command a block's steps name on the
// binary the component's TerraformBinary names. The block spells the command
// terraform: a placeholder opening a value is invalid YAML to check-yaml, and
// quoting it would change every Terraform repo's workflow.
func withTerraformBinary(content, binary string) string {
	if binary == "terraform" {
		return content
	}
	return terraformCommandRE.ReplaceAllString(content, "${1}"+binary)
}

// setupBlockFor names the block that puts on PATH what a component's checks
// and hooks call: its category's setup, or OpenTofu's where it runs tofu.
func setupBlockFor(category, terraformBinary string) string {
	if terraformBinary == config.OpenTofu {
		return openTofuSetup
	}
	return category + SetupSuffix
}

// AddedFindingsJob names the job failing a change on a high or critical
// finding its base lacks, and the block it is built from. Every generated
// workflow carries it, because it reads every stack's files at once.
const AddedFindingsJob = "added-findings"

// runInFullByStackJob names, per category, the hooks its own job already runs
// in full, which the hooks job leaves out. The go job's `go test ./...` holds
// every test the go-test hook's -short run does.
var runInFullByStackJob = map[string][]string{config.StackGo: {"go-test-repo-mod"}}

// answersFromTheBox names the hooks whose verdict depends on what the box holds.
// refcheck tests a `~` path against the filesystem. A desk installs other repos
// under `~` and a runner does not. So when a line names such a path, the commit
// hook passes it and CI fails it.
var answersFromTheBox = []string{"refcheck"}

// HooksToRun lists every hook a standard block put in the config, by id, at the
// pre-commit stage. Generate drops from it each hook runInFullByStackJob names
// for a stack job it emits.
//
// A hook in a custom section is the repo's own and stays out. Some need a
// workstation, such as one that drives an editor or a local stack, and a repo
// runs the rest in a custom step of its own. A hook off the pre-commit stage
// grades something a pushed tree does not carry, such as a commit message. A
// hook in answersFromTheBox runs only at commit.
//
// By id rather than by Selector, because `pre-commit run <id>` also runs every
// hook carrying that id under an alias, and all of them are wanted.
func HooksToRun(preCommitConfig string) []string {
	var hooks []string
	for _, hook := range precommit.GeneratedHooks(preCommitConfig) {
		if len(hook.Stages) > 0 && !slices.Contains(hook.Stages, "pre-commit") || slices.Contains(answersFromTheBox, hook.ID) {
			continue
		}
		if !slices.Contains(hooks, hook.ID) {
			hooks = append(hooks, hook.ID)
		}
	}
	return hooks
}

// joinSteps is one job's steps from several blocks, a blank line apart.
func joinSteps(blocks ...string) string {
	return strings.Join(slices.DeleteFunc(blocks, func(block string) bool { return block == "" }), "\n\n")
}

// hookPlaceholder marks the hooks block's step that becomes one step per hook.
const hookPlaceholder = "{{hook}}"

// applyHooks repeats the hooks block's hook step once per hook, a blank line
// apart. That step runs from the first line naming hookPlaceholder to the next
// blank line, so the comments above it are written once.
//
// A hook that callsGitHub keeps the step's GITHUB_TOKEN. Every other hook's
// step drops it, so third-party code holds a token only where GitHub's rate
// limit demands one.
func applyHooks(block string, hooks []string) (string, error) {
	lines := strings.Split(block, "\n")
	start := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, hookPlaceholder) })
	if start < 0 {
		return "", fmt.Errorf("the %s block has no step naming %s to run %s in", HooksJob, hookPlaceholder, strings.Join(hooks, ", "))
	}
	end := start
	for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
		end++
	}
	withToken := strings.Join(lines[start:end], "\n")
	tokenless := strings.Join(withoutToken(lines[start:end]), "\n")
	steps := make([]string, len(hooks))
	for i, hook := range hooks {
		template := tokenless
		if callsGitHub(hook) {
			template = withToken
		}
		steps[i] = strings.ReplaceAll(template, hookPlaceholder, hook)
	}
	return strings.Join(slices.Concat(lines[:start], []string{strings.Join(steps, "\n\n")}, lines[end:]), "\n"), nil
}

// withoutToken is a step's lines with no GITHUB_TOKEN, and with no env: where
// the token was all it held.
func withoutToken(step []string) []string {
	kept := slices.DeleteFunc(slices.Clone(step), func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "GITHUB_TOKEN:")
	})
	indent := func(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }
	return slices.DeleteFunc(kept, func(line string) bool {
		at := slices.Index(kept, line)
		return strings.TrimSpace(line) == "env:" && (at+1 == len(kept) || indent(kept[at+1]) <= indent(line))
	})
}

// callsGitHub reports whether hook is tflint, at the root or suffixed with a
// component's directory. Its --init installs the plugins a .tflint.hcl names
// from GitHub, which rate-limits a runner that does not authenticate.
func callsGitHub(hook string) bool {
	return hook == gitHubCallingHook || strings.HasPrefix(hook, gitHubCallingHook+"-")
}

// gitHubCallingHook is the one hook whose step keeps GITHUB_TOKEN, by its id at
// the root.
const gitHubCallingHook = "tflint"

// applyForgeFiles resolves the hooks block's {{forgefiles}} placeholder to a
// shell case pattern matching each file that forge writes or requires and a
// hook's result depends on. A change to one makes the job check every file. The
// block itself names only the files that forge declares nowhere else.
func applyForgeFiles(content string) string {
	names := []string{precommit.ConfigPath, NodeVersionFile, filepath.Base(WorkflowPath)}
	for _, tool := range precommit.ToolConfigs {
		names = append(names, filepath.Base(tool.Rel))
	}
	return strings.ReplaceAll(content, "{{forgefiles}}", strings.Join(names, " | "))
}

// jobTitle is a component job's name in the run's listing: its block's title,
// and the directory when the component is not at the root. Where dir is an
// expression, the name makes that choice when the job runs.
func jobTitle(title string, dir directory) string {
	const before = " in "
	if dir.expression {
		return title + interpolated(dir.path+" != '.' && format('"+before+"{0}', "+dir.path+") || ''")
	}
	if dir.path == "." {
		return title
	}
	return title + before + dir.path
}

// blockTitle is a block's description line, which names its job in the run's
// listing.
func blockTitle(content string) string {
	first, _, _ := strings.Cut(content, "\n")
	title, found := strings.CutPrefix(strings.TrimSpace(first), "# ")
	if !found {
		return ""
	}
	return title
}

// JobName is the workflow job id for a component: the stack, plus the directory
// when the repo holds more than one component of that stack.
func JobName(component config.Component) string {
	return component.Stack + precommit.DirSuffix(component.Dir)
}

// pythonFloorsBlock names the block that tests a python component at each
// dependency's declared floor, in a job of its own beside the python job.
const pythonFloorsBlock = "python-floors"

// FloorsJobName is the workflow job id of a python component's floors job:
// its python job's id, then -floors.
func FloorsJobName(component config.Component) string {
	return JobName(component) + "-floors"
}

// repeatedSection is a before: section as another job runs it, with its marker
// line rewritten so extraction does not read the copy as a second section. A
// copy read back would overwrite the original's edits on the next write.
func repeatedSection(section string) string {
	if section == "" {
		return ""
	}
	lines := strings.Split(section, "\n")
	lines[0] = repeatedMarkerRE.ReplaceAllString(lines[0], "${1}# repeated from custom:${2}")
	return strings.Join(lines, "\n")
}

var repeatedMarkerRE = regexp.MustCompile(`^(\s*)# > custom:(\S+)`)

// loadBlock returns the block whose name matches, or "" when none does.
func loadBlock(blocksFS fs.FS, name string) (string, error) {
	var found string
	err := fs.WalkDir(blocksFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || precommit.BlockName(path) != name {
			return nil
		}
		data, readErr := fs.ReadFile(blocksFS, path)
		if readErr != nil {
			return readErr
		}
		found = strings.TrimRight(string(data), "\n")
		return nil
	})
	if err != nil {
		return "", err
	}
	return found, nil
}

// stripDescription drops a block's leading description comment, which the
// generated: marker replaces.
func stripDescription(content string) string {
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[0]), "# ") {
		return strings.Join(lines[1:], "\n")
	}
	return content
}

// indentComment aligns a block's own comments with the steps they annotate.
// Column-zero comments are valid YAML but read as if they escaped the job.
func indentComment(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "#") {
			lines[i] = "      " + line
		}
	}
	return strings.Join(lines, "\n")
}

// directory is a component's directory as a rendered workflow writes it. In a
// repository's validate.yml it is a path from the repo root, "." at the root.
// In the shared workflow it is an expression, because a matrix entry or the
// components input names the directory when the job runs.
type directory struct {
	path       string
	expression bool
}

// pathOf is a declared component directory as a path from the repo root.
func pathOf(dir string) directory {
	return directory{path: workspacePath(dir)}
}

// fillDir resolves the {{dir}} placeholder to dir. Action inputs
// (go-version-file, cache-dependency-path) resolve from the workspace root
// regardless of the job's working-directory, so any path in one has to carry
// the component path explicitly. Where dir is an expression, a {{dir}} opening
// an expression's string literal becomes a format() of it, because an
// expression holds no ${{ }}.
func fillDir(content string, dir directory) string {
	if !dir.expression {
		return strings.ReplaceAll(content, "{{dir}}", dir.path)
	}
	content = dirLiteralRE.ReplaceAllString(content, "format('{0}$1', "+dir.path+")")
	return strings.ReplaceAll(content, "{{dir}}", interpolated(dir.path))
}

// dirLiteralRE matches an expression string literal opening with {{dir}},
// capturing what follows it.
var dirLiteralRE = regexp.MustCompile(`'\{\{dir\}\}([^']*)'`)

// workspacePath is a component's directory as an action input names it, where
// the repo root is ".".
func workspacePath(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// goModules lists each Go component's directory once, in declaration order.
// The hooks job sets Go up for every one of them.
func goModules(components []config.Component) []string {
	var dirs []string
	for _, component := range components {
		dir := workspacePath(component.Dir)
		if precommit.StackToCategory(component.Stack) == config.StackGo && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// applyGoCache resolves a Go setup step's {{gocache}} placeholder to whether
// the step restores setup-go's dependency cache, and its {{gosums}} placeholder
// to the go.sum files that cache is keyed on. dir is the step's own module, and
// modules is every module its job sets Go up for, first to last.
//
// A hosted runner starts empty every time, so there the cache is the whole
// point. A self-hosted runner keeps GOMODCACHE and GOCACHE between jobs, so it
// has nothing to gain — and restoring one costs it: the archive untars over a
// module cache that already holds every file, tar fails on each and exits 2,
// and the step writes a "Cannot open: File exists" line per module into the run
// log before reporting the cache as not found. One such step reached 153k lines
// and 29 MB, which is then a log the ingest webhook downloads and parses.
//
// A hosted job that sets Go up for several modules fails the same way on its
// own. Every module's setup-go restores into the same GOMODCACHE and GOCACHE,
// so each restore after the first untars over the files the one before it
// wrote. One such job wrote 8,803 of those lines into a passing run, and a
// reader taking a run's first error line as its failure read tar's instead of
// the step that failed. So only the job's first setup-go restores, keyed on
// every module's go.sum, and the cache it saves at the end of the job holds
// what every module downloaded.
func applyGoCache(content, dir string, modules []string, runner Runner) string {
	restores := !runner.IsSelfHosted() && len(modules) > 0 && workspacePath(modules[0]) == workspacePath(dir)
	keyedOn := []string{dir}
	if restores {
		keyedOn = modules
	}
	return fillGoCache(content, strconv.FormatBool(restores), func(indent string) string { return goSumsValue(keyedOn, indent) })
}

// fillGoCache resolves a Go setup step's {{gocache}} placeholder to restores,
// and its {{gosums}} placeholder to what goSums writes for a line at that
// line's indent.
func fillGoCache(content, restores string, goSums func(indent string) string) string {
	lines := strings.Split(strings.ReplaceAll(content, "{{gocache}}", restores), "\n")
	for i, line := range lines {
		if before, after, found := strings.Cut(line, "{{gosums}}"); found {
			indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
			lines[i] = before + goSums(indent) + after
		}
	}
	return strings.Join(lines, "\n")
}

// goSumsValue is cache-dependency-path's value for the go.sum in each module
// directory, on a line indented by indent. One file is a quoted path. Several
// are a literal block holding a path per line, each of which setup-go hashes.
func goSumsValue(modules []string, indent string) string {
	if len(modules) == 1 {
		return fmt.Sprintf("%q", workspacePath(modules[0])+"/go.sum")
	}
	value := "|"
	for _, dir := range modules {
		value += "\n" + indent + "  " + workspacePath(dir) + "/go.sum"
	}
	return value
}
