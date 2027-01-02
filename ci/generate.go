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

// SwiftAppProject is the XcodeGen spec in a swift app's directory, which its
// Xcode project is generated from. A swift component whose directory lacks it
// is a package, built from its Package.swift.
const SwiftAppProject = "project.yml"

// projectFiles names, per category, the files in a component's directory that
// its job's first step reads, and fails without. A swift job reads either one.
var projectFiles = map[string][]string{
	config.StackGo:     {"go.mod"},                         // setup-go's go-version-file
	config.StackPython: {"pyproject.toml"},                 // uv sync
	config.StackRust:   {"Cargo.toml"},                     // cargo build
	config.StackSwift:  {SwiftAppProject, "Package.swift"}, // xcodegen generate, or swift test
	config.StackVue:    {"package.json"},                   // npm run build, for a node component too
}

// ProjectFiles are the repo-relative paths that the component's job reads
// first, any one of which it runs from, or none where its stack's job reads
// none. The ci die refuses to write the workflow where none is present.
func ProjectFiles(component config.Component) []string {
	var paths []string
	for _, name := range projectFiles[precommit.StackToCategory(component.Stack)] {
		paths = append(paths, filepath.Join(component.Dir, name))
	}
	return paths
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

// The labels below are the fleet library's runner label vocabulary, as a job
// asks for them. A self-hosted job asks self-hosted, one trust and one pod:
// RunnerLabel or ReleaseLabel, then DaemonFreeLabel or DockerLabel. GitHub
// offers a job only to a set that carries every label it asks for.

// RunnerLabel promises pull request trust. Every pull request set carries it,
// and no release set does.
const RunnerLabel = "private-ci"

// ReleaseLabel promises main's trust. Only a repo's -release sets carry it, so
// a release never waits behind pull request CI.
const ReleaseLabel = "release"

// DaemonFreeLabel is carried by every set with no Docker daemon. A job that
// starts no container asks for it, so it never takes a Docker seat.
const DaemonFreeLabel = "daemon-free"

// DockerLabel is carried by every set with a Docker daemon. A job that starts
// a container asks for it, so a runner with no daemon never takes that job.
const DockerLabel = "docker"

// poolLabels are the labels a repo or a component may declare as its runner
// labels. A job declaring none asks DaemonFreeLabel. GitHub holds a job whose
// labels no runner carries in the queue for a day before failing it, and says
// nothing in that time.
var poolLabels = []string{DockerLabel}

// jobLabels are every label a generated job may ask for beside self-hosted.
var jobLabels = []string{RunnerLabel, ReleaseLabel, DaemonFreeLabel, DockerLabel}

// scaleSetPrefix opens every scale set's name, as in ci-<repo>-docker. ARC
// labels each set with its own name. So a job asking for one reaches a
// self-hosted runner, whatever else it asks.
const scaleSetPrefix = "ci-"

// Runner is the runs-on value of a generated job.
//
// A named type rather than a bool beside the release gate: two adjacent
// booleans at a call site are swappable, and swapping these two points a public
// repo at a private network.
type Runner string

// SelfHosted is a runner inside a private network, for a job that starts no
// container. GitHub bills Actions minutes for hosted runners only, so a private
// repo has no other way to run CI at all.
//
// Linux and X64 are added by GitHub and are not written here. The self-hosted
// label is, and it is the first token of this value.
const SelfHosted Runner = "[self-hosted, " + RunnerLabel + ", " + DaemonFreeLabel + "]"

// Hosted is GitHub's own image, at the release the declaration pins. Actions is
// unmetered on a public repo, so the minutes it spends cost nothing.
func Hosted(manifest *toolchain.Toolchain) Runner {
	return Runner(manifest.HostedRunner)
}

// RunnerFor picks the runner a repo's generated jobs ask for.
//
// Anything not positively declared private takes the hosted image, and the
// direction of that default is the whole safety property. A fork's pull request
// on a public repo runs the fork's own code on whatever runner it lands on, and
// a self-hosted runner sits inside a private network. A repo the registry does
// not describe therefore stays hosted.
//
// labels are the repo's declared runner labels, asked on every generated job
// that starts a container. They are refused on a repo that is not private,
// because a hosted image carries no custom label and every job would queue. A
// label no self-hosted runner carries is refused for the same reason.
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

// poolWith is the self-hosted pool asked with labels, or with DaemonFreeLabel
// where labels name no pod. A label no self-hosted runner carries is refused.
func poolWith(labels []string) (Runner, error) {
	for _, label := range labels {
		if !slices.Contains(poolLabels, label) {
			return "", fmt.Errorf("runner label %q is carried by no self-hosted runner; expected one of %s",
				label, strings.Join(poolLabels, ", "))
		}
	}
	if !slices.Contains(labels, DockerLabel) {
		return SelfHosted, nil
	}
	return dockerPool, nil
}

// dockerPool is the self-hosted pool's Docker seats, for a job that starts a
// container.
const dockerPool Runner = "[self-hosted, " + RunnerLabel + ", " + DockerLabel + "]"

// Runners says where each kind of generated job runs. The hooks job starts no
// container even where a component's job does, so it takes a daemon-free
// runner. So does each component whose tests start none.
type Runners struct {
	Jobs  Runner
	Hooks Runner
	// Components is the runner of each component that declares runner labels,
	// and of each swift component, by JobName. Every other component's jobs
	// take Jobs.
	Components map[string]Runner
	// AlsoOnJobs names, by JobName, each component whose jobs run on Jobs as
	// well as on their own runner: a swift package, whose tests run on macOS
	// and again on the hosted Ubuntu image.
	AlsoOnJobs map[string]bool
	// Release says the repo keeps -release sets, so each job's runs on main ask
	// ReleaseLabel in place of RunnerLabel.
	Release bool
}

// WithReleaseRuns sends each generated job's runs on main to the repo's
// -release sets where release holds. A hosted image has no such set, so repo
// is refused off the self-hosted pool.
func (r Runners) WithReleaseRuns(repo string, release bool) (Runners, error) {
	if !release {
		return r, nil
	}
	if !r.Jobs.IsSelfHosted() {
		return Runners{}, fmt.Errorf("release runner sets are declared on %s, a repo not declared private; a hosted image has no scale set", repo)
	}
	r.Release = true
	return r, nil
}

// WithComponentLabels sends the jobs of each component declaring runner labels
// to the pool with those labels, and leaves every other job where it is. repo
// names the registry row in each refusal. The repo's own runner labels already
// reach every job, so a component's labels beside them are refused.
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
		if slices.ContainsFunc(r.Jobs.labels(), func(label string) bool { return slices.Contains(poolLabels, label) }) {
			return Runners{}, fmt.Errorf("%s beside the repo's own runner_labels, which already reach every job; expected the labels on the component alone", named)
		}
		r.Components = maps.Clone(r.Components)
		if r.Components == nil {
			r.Components = map[string]Runner{}
		}
		r.Components[JobName(component)] = own
	}
	return r, nil
}

// WithSwift sends each swift component's jobs to the hosted macOS image the
// declaration pins, and a package's jobs to Jobs as well. isApp reports
// whether a component's directory holds SwiftAppProject. repo names the
// registry row in each refusal. The macOS image is hosted, so a repo declared
// private is refused, as is a declaration that pins no macOS image.
func (r Runners) WithSwift(repo string, manifest *toolchain.Toolchain, components []config.Component, isApp func(config.Component) bool) (Runners, error) {
	for _, component := range components {
		if component.Stack != config.StackSwift {
			continue
		}
		named := fmt.Sprintf("%s declares the swift component %s", repo, JobName(component))
		if r.Jobs.IsSelfHosted() {
			return Runners{}, fmt.Errorf("%s and is declared private; its job runs on GitHub's hosted macOS image, which bills a private repo's minutes", named)
		}
		if manifest.MacOSRunner == "" {
			return Runners{}, fmt.Errorf("%s, and the versions file pins no runners.macos for its job to run on", named)
		}
		r.Components = maps.Clone(r.Components)
		if r.Components == nil {
			r.Components = map[string]Runner{}
		}
		r.Components[JobName(component)] = Runner(manifest.MacOSRunner)
		if isApp(component) {
			continue
		}
		r.AlsoOnJobs = maps.Clone(r.AlsoOnJobs)
		if r.AlsoOnJobs == nil {
			r.AlsoOnJobs = map[string]bool{}
		}
		r.AlsoOnJobs[JobName(component)] = true
	}
	return r, nil
}

// runnersOf is each runner a component's jobs run on: its own, then Jobs where
// AlsoOnJobs names the component.
func (r Runners) runnersOf(component config.Component) []Runner {
	own := r.ForComponent(component)
	if r.AlsoOnJobs[JobName(component)] && own != r.Jobs {
		return []Runner{own, r.Jobs}
	}
	return []Runner{own}
}

// ForComponent is the runner a component's generated jobs take: its own where
// WithComponentLabels or WithSwift chose one, and Jobs otherwise.
func (r Runners) ForComponent(component config.Component) Runner {
	if own, ok := r.Components[JobName(component)]; ok {
		return own
	}
	return r.Jobs
}

// onMain is the runner own's runs on main take: own with ReleaseLabel in place
// of RunnerLabel where the repo keeps release sets, and own otherwise.
func (r Runners) onMain(own Runner) Runner {
	if !r.Release || !own.IsSelfHosted() {
		return own
	}
	labels := own.labels()
	for i, label := range labels {
		if label == RunnerLabel {
			labels[i] = ReleaseLabel
		}
	}
	return poolRunner(labels)
}

// labels is the pool runner's labels, and none for a hosted image.
func (r Runner) labels() []string {
	return flowLabels(string(r))
}

// flowLabels reads a runs-on value written as a YAML flow list, such as
// [self-hosted, private-ci], as its labels. A value that is not one, such as a
// hosted image's name, has none.
func flowLabels(value string) []string {
	inner, ok := strings.CutPrefix(value, "[")
	if !ok {
		return nil
	}
	inner, ok = strings.CutSuffix(inner, "]")
	if !ok {
		return nil
	}
	labels := strings.Split(inner, ",")
	for i := range labels {
		labels[i] = strings.TrimSpace(labels[i])
	}
	return labels
}

// poolRunner is the runner asking for labels, written as the flow list that
// flowLabels reads.
func poolRunner(labels []string) Runner {
	return Runner("[" + strings.Join(labels, ", ") + "]")
}

// runsOn is what a generated job's runs-on says: its own runner, or, where the
// repo keeps release sets, its release runner on main and its own runner
// everywhere else.
func (r Runners) runsOn(own Runner) Runner {
	if main := r.onMain(own); main != own {
		return Runner(fmt.Sprintf("${{ github.ref == 'refs/heads/main' && fromJSON('%s') || fromJSON('%s') }}",
			main.JSON(), own.JSON()))
	}
	return own
}

// labelsInput is own as an input of the shared workflow reads it, a JSON array
// of labels, as a YAML value: one array, or, where the repo keeps release sets,
// an expression choosing the release array on main.
func (r Runners) labelsInput(own Runner) string {
	return onMainOr(r.onMain(own).labelsJSON(), own.labelsJSON())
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
	return poolRunner(labels), true
}

// JSON is the runner as GitHub's fromJSON reads it: a list of labels for the
// pool, a string for a hosted image.
func (r Runner) JSON() string {
	if !strings.HasPrefix(string(r), "[") {
		encoded, _ := json.Marshal(string(r))
		return string(encoded)
	}
	return r.labelsJSON()
}

// labelsJSON is the runner as a JSON array of labels, a hosted image's one
// label included.
func (r Runner) labelsJSON() string {
	encoded, _ := json.Marshal(r.labelNames())
	return string(encoded)
}

// labelNames is the runner's labels, a hosted image's one label included.
func (r Runner) labelNames() []string {
	if labels := r.labels(); labels != nil {
		return labels
	}
	return []string{string(r)}
}

// Everywhere puts every generated job on one runner.
func Everywhere(runner Runner) Runners {
	return Runners{Jobs: runner, Hooks: runner}
}

// RunnersFor picks the runners a repo's generated jobs ask for: RunnerFor's
// for every job, and for the jobs that start no container the pool asking
// DaemonFreeLabel, where the repo is private.
func RunnersFor(private bool, labels []string, manifest *toolchain.Toolchain) (Runners, error) {
	runner, err := RunnerFor(private, labels, manifest)
	if err != nil {
		return Runners{}, err
	}
	if !runner.IsSelfHosted() {
		return Everywhere(runner), nil
	}
	return Runners{Jobs: runner, Hooks: SelfHosted}, nil
}

// IsSelfHosted reports whether this runner is the self-hosted pool, with or
// without labels beside it.
func (r Runner) IsSelfHosted() bool {
	return onThePool(string(r))
}

// onThePool reports whether a runs-on value names the self-hosted pool, with
// one trust and any of the labels its runners carry. A job asking for one of
// them reaches a runner, whatever the repo's generated jobs ask for.
func onThePool(value string) bool {
	labels := flowLabels(value)
	if len(labels) < 2 || labels[0] != "self-hosted" || (labels[1] != RunnerLabel && labels[1] != ReleaseLabel) {
		return false
	}
	for _, label := range labels[2:] {
		if !slices.Contains(jobLabels, label) && !namesAScaleSet(label) {
			return false
		}
	}
	return true
}

// namesAScaleSet reports whether label is a scale set's own name.
func namesAScaleSet(label string) bool {
	return strings.HasPrefix(label, scaleSetPrefix)
}

// yamlSingleQuoted is value as a single-quoted YAML scalar.
func yamlSingleQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// ActionlintConfig declares to jactionlint the runner labels it cannot
// discover.
//
// jactionlint knows the hosted images that existed at its release, so a pinned
// image newer than the pinned jactionlint is reported as an unknown label. The
// self-hosted pool is on no list at all. Either one fails the repo's
// jactionlint hook on the next commit. So the hosted image is declared, and
// beside it the macOS image, which a hand-written job such as a TestFlight
// upload asks for.
//
// The pool is declared only where the repo takes the self-hosted runner.
// jactionlint 1 then refuses a public repo's hand-written job asking for the
// pool. jactionlint 2 accepts it, because a public repo's list stays loose. So
// the ci die reports that job itself, through SelfHostedJobs.
//
// A private repo gets every label a generated job may ask for, whatever its
// own generated jobs ask for. A hand-written job starting a container asks for
// DockerLabel in a repo whose generated jobs need no daemon. It also gets every
// label of the manifest's runner label vocabulary, so a hand-written job may
// ask for any of them. No set's own name is declared. So a job asking for a
// set by its name fails the hook.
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
func ActionlintConfig(manifest *toolchain.Toolchain, runner Runner) string {
	strict := ""
	labels := "    - " + manifest.HostedRunner + "\n"
	if manifest.MacOSRunner != "" {
		labels += "    - " + manifest.MacOSRunner + "\n"
	}
	if runner.IsSelfHosted() {
		strict = "  strict-labels: true\n"
		var written []string
		for _, label := range slices.Concat([]string{"self-hosted"}, jobLabels, manifest.SelfHostedLabels) {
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

// ValidateJob names the job of a repository's validate.yml that calls the
// shared workflow. A check of the shared workflow is listed under its name, as
// `validate / <job name>`.
const ValidateJob = "validate"

// ownPushRun holds on a push run of validate.yml itself. Inside a workflow
// that a release calls, every github value is the release's, workflow_ref
// included, so a release's call never matches.
const ownPushRun = "github.event_name == 'push' && contains(github.workflow_ref, '/" + WorkflowPath + "@')"

// SharedValidateUses is what a caller's uses names, without its ref, and the
// actions entry in the declaration that pins its release.
const SharedValidateUses = SharedWorkflowsRepo + "/" + SharedValidatePath

// sharedValidateRef is the uses value of the validate job: the shared workflow
// at the commit the declaration pins, with its release beside it, or at the
// release alone where the declaration names no commit.
func sharedValidateRef(manifest *toolchain.Toolchain) (string, error) {
	ref, err := sharedWorkflowsRef(manifest)
	if err != nil {
		return "", err
	}
	return SharedValidateUses + "@" + ref, nil
}

// sharedWorkflowsRef is what a uses line names SharedWorkflowsRepo at, after
// its @. It is the commit the declaration pins with its release beside it, or
// the release alone. The caller's cache restores call their action at the
// same ref, so they move with the shared workflow.
func sharedWorkflowsRef(manifest *toolchain.Toolchain) (string, error) {
	action, ok := manifest.ActionFor(SharedValidateUses)
	if !ok || action.Version == "" {
		return "", fmt.Errorf("the versions file pins no release of %s, which every generated validate.yml calls; expected an actions entry naming it", SharedValidateUses)
	}
	if action.Sha != "" {
		return action.Sha + " # " + action.Version, nil
	}
	return action.Version, nil
}

// sharedComponent is one component as the shared workflow's components input
// lists it. RunsOn and UVPython are set only where they differ from the
// runs-on and uv-python inputs.
type sharedComponent struct {
	Dir      string          `json:"dir"`
	RunsOn   json.RawMessage `json:"runs-on,omitempty"`
	UVPython string          `json:"uv-python,omitempty"`
}

// callComponents is what one call of the shared workflow is passed: each stack
// it runs, and each stack's components on a pull request's run and on main.
type callComponents struct {
	stacks   []string
	pr, main map[string][]sharedComponent
}

func newCallComponents() *callComponents {
	return &callComponents{stacks: []string{}, pr: map[string][]sharedComponent{}, main: map[string][]sharedComponent{}}
}

// add lists c once for each of owns, so the shared workflow's matrix gives
// each runner its own job.
func (call *callComponents) add(c declaredComponent, owns []Runner, uvPython string, runners Runners) {
	for _, own := range owns {
		for _, entries := range []struct {
			into   map[string][]sharedComponent
			runner Runner
			jobs   Runner
		}{{call.pr, own, runners.Jobs}, {call.main, runners.onMain(own), runners.onMain(runners.Jobs)}} {
			entry := sharedComponent{Dir: workspacePath(c.Dir), UVPython: uvPython}
			if entries.runner != entries.jobs {
				entry.RunsOn = json.RawMessage(entries.runner.labelsJSON())
			}
			entries.into[c.category] = append(entries.into[c.category], entry)
		}
	}
	if !slices.Contains(call.stacks, c.category) {
		call.stacks = append(call.stacks, c.category)
	}
}

// DockerChecks are what a repo's validation runs on a Docker daemon beside its
// components: its dev stack's smoke and each image its release builds. The
// registry declares both, ReleaseImageBuilds reads each image from its release
// job, and the shared workflow runs them.
type DockerChecks struct {
	StackSmoke  *config.StackSmoke
	ImageBuilds []ImageBuild
}

// sharedStackSmoke is a stack smoke as the shared workflow's stack-smoke input
// reads it. EnvFiles is comma-separated, the list COMPOSE_ENV_FILES takes.
type sharedStackSmoke struct {
	ComposeFile string `json:"compose-file"`
	EnvFiles    string `json:"env-files,omitempty"`
	Command     string `json:"command,omitempty"`
	Playwright  string `json:"playwright,omitempty"`
}

// sharedImageBuild is one image as the shared workflow's image-builds input
// lists it, with its build arguments one a line, as image-build.yml reads them.
type sharedImageBuild struct {
	Image     string `json:"image"`
	Context   string `json:"context"`
	File      string `json:"file,omitempty"`
	Target    string `json:"target,omitempty"`
	Platforms string `json:"platforms,omitempty"`
	CacheRef  string `json:"cache-ref,omitempty"`
	BuildArgs string `json:"build-args,omitempty"`
}

// inputs are d as the validate call's with: lines. A stack smoke naming no
// compose file is refused, because it does not say what its job would start.
func (d DockerChecks) inputs() ([]string, error) {
	var lines []string
	if smoke := d.StackSmoke; smoke != nil {
		if smoke.ComposeFile == "" {
			return nil, fmt.Errorf("stack_smoke names no compose_file; expected the dev stack's compose file, from the repo root")
		}
		lines = append(lines, "      "+StackSmokeInput+": "+yamlSingleQuoted(jsonOf(sharedStackSmoke{
			ComposeFile: smoke.ComposeFile, EnvFiles: strings.Join(smoke.EnvFiles, ","),
			Command: smoke.Command, Playwright: smoke.Playwright,
		})))
	}
	if len(d.ImageBuilds) == 0 {
		return lines, nil
	}
	images := make([]sharedImageBuild, 0, len(d.ImageBuilds))
	for _, build := range d.ImageBuilds {
		images = append(images, sharedImageBuild{
			Image: build.Image, Context: workspacePath(build.Context), File: build.File, Target: build.Target,
			Platforms: build.Platforms, CacheRef: build.CacheRef, BuildArgs: strings.Join(build.BuildArgs, "\n"),
		})
	}
	return append(lines, "      "+ImageBuildsInput+": "+yamlSingleQuoted(jsonOf(images))), nil
}

// dockerRunner is the runner a repo's DockerChecks take: the pool's Docker
// seats on a private repo, where jobs otherwise ask for daemon-free ones, and
// a hosted image, whose VM runs Docker, otherwise.
func (r Runners) dockerRunner() Runner {
	if !r.Jobs.IsSelfHosted() {
		return r.Jobs
	}
	return dockerPool
}

// declaredComponent is a component with the blocks its category renders.
type declaredComponent struct {
	config.Component
	category, terraformBinary, setup, checks string
}

// Generate composes the repo's validate.yml from its declared components. It
// is a caller of the shared workflow that GenerateSharedValidate renders from
// the same blocks, at the release the declaration pins. Each fact of the repo
// is an input: its stacks, its components with their directories and labels,
// the hooks to run, the Terraform binary, its Python and its runner labels.
//
// A generated job holding a before: section is one no input can carry, because
// the section sets up what the job's own steps need. So that job stays whole
// in this file beside the call, its floors job with it, and the shared
// workflow is passed the other components. A kept job opens with the main
// scope's cache restores where its runner is self-hosted, as the shared job
// does. It runs beside the call rather than after it, so it never waits for
// the shared jobs, and it runs again on a push whose tree already passed.
//
// The hooks job goes to the call unless a before:hooks section holds it, or a
// kept component's stack is one the shared hooks job would not set up for it.
// An after: section of a job the call runs becomes a job of its own here,
// AfterJobName, beside the call. That job checks the commit out, restores the
// generated job's caches, sets up what the generated job set up before its
// checks, and runs the section's steps. An after: section of a kept job stays
// in it, after the job's own steps.
//
// An after:all section's jobs stay here as well. Each of them and each
// AfterJobName job needs the caller's own already-passed job, and skips where
// it found the tree passed. So they start beside the call rather than once
// every job in it ends.
//
// preCommitConfig is the repo's committed pre-commit config, or "" where forge
// maintains none, and the hooks job runs its hooks. pythonFloors is
// PythonFloors for the repo. uv runs on the highest of them, and a python job
// whose own floor is lower runs on that one. docker is the repo's stack smoke
// and the images its release builds, which the validate call passes on, with
// the Docker seats they take on a private repo.
func Generate(
	blocksFS fs.FS,
	manifest *toolchain.Toolchain,
	components []config.Component,
	preCommitConfig string,
	customSections map[string]string,
	releaseGated ReleaseGating,
	pythonFloors map[string]string,
	runners Runners,
	docker DockerChecks,
) (string, error) {
	if err := config.TerraformCLIError(components); err != nil {
		return "", err
	}
	dockerInputs, err := docker.inputs()
	if err != nil {
		return "", err
	}
	ref, err := sharedWorkflowsRef(manifest)
	if err != nil {
		return "", err
	}
	uses := SharedValidateUses + "@" + ref
	checkout, err := loadBlock(blocksFS, "checkout")
	if err != nil {
		return "", err
	}
	shared := stripDescription(checkout)

	declared, err := declare(blocksFS, components)
	if err != nil {
		return "", err
	}
	kept := keptInCaller(declared, customSections)
	keepHooks := hooksStayInCaller(declared, kept, customSections)
	highest := highestFloor(pythonFloors)
	// A self-hosted runner reaches the homelab's registry, and a hosted one
	// does not, so only a private repo's jobs restore and save the archives.
	caches := runners.Jobs.IsSelfHosted()
	categories := categoriesOf(declared)
	restoresOf := func(tools []cachedTool) (string, error) {
		if !caches {
			return "", nil
		}
		resolved, err := declaredIn(tools, categories)
		if err != nil {
			return "", err
		}
		return callerCacheRestoreSteps(blocksFS, resolved, ref)
	}

	var (
		jobs                  int
		jobCategories         []string
		hookSetups            []string
		callerJobs, afterJobs []callerJob
		terraformCLI          string
	)
	// validated is what the validate call runs. warmed is what the main-caches
	// call fills the caches for, the kept components among them, because a kept
	// job restores the archives its component's shared job would.
	validated, warmed := newCallComponents(), newCallComponents()
	pass := func(c declaredComponent, owns []Runner, uvPython string) {
		validated.add(c, owns, uvPython, runners)
		warmed.add(c, owns, uvPython, runners)
	}
	hookGoModules := goModules(components)
	for _, c := range declared {
		if c.terraformBinary != "terraform" {
			terraformCLI = c.terraformBinary
		}
		// Rendered for its directory here, because the hooks job carries one
		// for every component and has no directory of its own. Two components
		// rendering the same setup need it once.
		if c.setup != "" {
			rendered := applyGoCache(fillDir(stripDescription(c.setup), pathOf(c.Dir)), c.Dir, hookGoModules, runners.Hooks)
			if !slices.Contains(hookSetups, rendered) {
				hookSetups = append(hookSetups, rendered)
			}
		}
		// A stack whose every check is a hook, such as shell, leaves them all to
		// the hooks job. So does a declared stack with no CI block, such as
		// docker, which keeps the map free to declare more than CI builds. Its
		// checks run in the hooks job, so runner labels on it would reach no job.
		if c.checks == "" {
			if len(c.RunnerLabels) > 0 {
				return "", fmt.Errorf("runner_labels %s are declared on the %s component, whose checks run in the hooks job; expected them on a component with a job of its own",
					strings.Join(c.RunnerLabels, ", "), JobName(c.Component))
			}
			// The shared hooks job sets a stack up from its components.
			if c.setup != "" {
				warmed.add(c, []Runner{runners.Jobs}, "", runners)
				if !keepHooks {
					validated.add(c, []Runner{runners.Jobs}, "", runners)
				}
			}
			continue
		}
		jobs++
		jobCategories = append(jobCategories, c.category)
		own := runners.ForComponent(c.Component)
		uvPython := ""
		if floor, ok := pythonFloors[c.Dir]; ok && c.category == config.StackPython && floor != highest {
			uvPython = floor
		}
		afters := slices.DeleteFunc(componentJobs(c), func(job string) bool {
			_, ok := customSections["after:"+job]
			return !ok
		})
		// A kept job, or one holding a section's steps, is one job on one runner,
		// so a component that runs on several would lose every runner but its own
		// without a word.
		if (kept[JobName(c.Component)] || len(afters) > 0) && len(runners.runnersOf(c.Component)) > 1 {
			return "", fmt.Errorf("validate.yml keeps a custom section in the %s job, whose component runs on %d runners; expected the section in a self-contained after:all job",
				JobName(c.Component), len(runners.runnersOf(c.Component)))
		}
		title := jobTitle(blockTitle(c.checks), pathOf(c.Dir))
		restores, err := restoresOf(stackCaches[c.category])
		if err != nil {
			return "", err
		}
		if !kept[JobName(c.Component)] {
			pass(c, runners.runnersOf(c.Component), uvPython)
			for _, job := range afters {
				setupSteps, err := sectionSetup(blocksFS, c, job, own)
				if err != nil {
					return "", err
				}
				afterJobs = append(afterJobs, callerJob{workflowJob{
					name: AfterJobName(job), title: sectionTitle(customSections["after:"+job], title), dir: c.Dir,
					checkout: shared, restores: restores, block: setupSteps, uvPython: uvPython,
					trimGoPaths: buildsGo(stackCaches[c.category]), afterJob: job,
				}, own})
			}
			continue
		}

		warmed.add(c, runners.runnersOf(c.Component), uvPython, runners)
		setupSteps := applyGoCache(stripDescription(c.setup), c.Dir, []string{c.Dir}, own)
		if slices.Contains(stacksOnSeveralRunners, c.category) {
			title += " on " + strings.Join(own.labelNames(), ", ")
		}
		job := workflowJob{
			name: JobName(c.Component), title: title, dir: c.Dir, checkout: shared, restores: restores,
			block: joinSteps(setupSteps, stripDescription(c.checks)), uvPython: uvPython, trimGoPaths: buildsGo(stackCaches[c.category]),
		}
		callerJobs = append(callerJobs, callerJob{job, own})
		if c.category != config.StackPython {
			continue
		}
		floors, err := loadBlock(blocksFS, pythonFloorsBlock)
		if err != nil {
			return "", err
		}
		if floors == "" {
			return "", fmt.Errorf("no %s block to test %s at its dependency floors in", pythonFloorsBlock, job.name)
		}
		floorsJob := workflowJob{
			name:     FloorsJobName(c.Component),
			title:    jobTitle(blockTitle(floors), pathOf(c.Dir)),
			dir:      c.Dir,
			checkout: shared,
			restores: restores,
			repeated: repeatedSection(customSections["before:"+job.name]),
			block:    stripDescription(floors),
			uvPython: uvPython,
		}
		callerJobs = append(callerJobs, callerJob{floorsJob, own})
	}

	configHooks, err := HooksToRun(preCommitConfig)
	if err != nil {
		return "", err
	}
	hooks := slices.DeleteFunc(configHooks, func(id string) bool {
		return slices.ContainsFunc(jobCategories, func(category string) bool {
			return slices.Contains(runInFullByStackJob[category], id)
		})
	})
	if len(hooks) > 0 {
		jobs++
	}
	if len(dockerInputs) > 0 {
		jobs++
	}
	if jobs == 0 {
		return "", ErrNoJobs
	}
	validatedHooks := hooks
	_, afterHooks := customSections["after:"+HooksJob]
	if len(hooks) > 0 && (keepHooks || afterHooks) {
		block, err := loadBlock(blocksFS, HooksJob)
		if err != nil {
			return "", err
		}
		if block == "" {
			return "", fmt.Errorf("no %s block to run %s in", HooksJob, strings.Join(hooks, ", "))
		}
		restores, err := restoresOf(hooksCaches)
		if err != nil {
			return "", err
		}
		steps := applyForgeFiles(stripDescription(block))
		job := workflowJob{name: HooksJob, title: blockTitle(block), checkout: shared, restores: restores, trimGoPaths: buildsGo(hooksCaches)}
		if keepHooks {
			hookSteps, err := applyHooks(steps, hooks)
			if err != nil {
				return "", err
			}
			job.block = joinSteps(append(slices.Clone(hookSetups), hookSteps)...)
			callerJobs = append(callerJobs, callerJob{job, runners.Hooks})
			validatedHooks = nil
		} else {
			// The section was written to follow the hooks job, so its job is the
			// hooks job without the hooks: each stack's setup, then every step of
			// the block ahead of the one that runs a hook, such as the fetch of
			// the base commit.
			setup, err := stepsAheadOfHooks(steps)
			if err != nil {
				return "", err
			}
			job.name, job.title, job.afterJob = AfterJobName(HooksJob), sectionTitle(customSections["after:"+HooksJob], job.title), HooksJob
			job.block = joinSteps(append(slices.Clone(hookSetups), withoutLeadingComment(setup))...)
			afterJobs = append(afterJobs, callerJob{job, runners.Hooks})
		}
	}

	// This workflow's own push run on main fills the main scope's caches only
	// where some job restores one: a job of the call, or one the caller keeps.
	// Elsewhere that run would hold a runner and fill nothing, so the caller
	// gets no job for it. Where a release validates main and the push run fills
	// the caches, it fills them alone, and every job of the validation skips it.
	fills := caches && fillsMainCaches(warmed.stacks, hooks)
	skipsOwnPushRun := fills && releaseGated == Gated
	var keptLines []string
	for _, job := range append(callerJobs, afterJobs...) {
		job.skipsOwnPushRun = skipsOwnPushRun
		keptLines = append(keptLines, job.render(manifest, customSections, job.runner, runners)...)
	}

	lines := []string{
		manifest.Stamp(),
		"name: CI",
		"",
		"# A pull request's run tests the pull request merged into its base. Its",
		"# title records that merge, whose tree the shared workflow's " + AlreadyPassedJob,
		"# job compares with a pushed tree. Every other run takes GitHub's default title.",
		"run-name: " + testedCommitTitle,
		"",
		"on:",
	}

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
	// A repo whose call has caches to fill takes push anyway, because only this
	// workflow's own push run fills main's caches. There the validation skips
	// the push, so nothing runs twice.
	if releaseGated == Ungated || fills {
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
		"# The workflow's token reads the repo and writes nothing. The validate job",
		"# grants the shared workflow the scopes its jobs use, and each of those jobs",
		"# declares its own. A workflow that calls this one grants the validate job the",
		"# same, as GrantValidateCallers writes. A job here that needs more declares it.",
		"permissions:",
	)
	lines = append(lines, permissionLines(workflowScopes, "  ", false)...)
	lines = append(lines, "")
	if highest != "" {
		lines = append(lines,
			"# uv runs on this Python rather than whatever the runner happens to",
			"# have. It is the highest requires-python floor among the components.",
			"env:",
			fmt.Sprintf("  UV_PYTHON: %q", highest),
			"",
		)
	}
	lines = append(lines,
		"jobs:",
		"",
		"  # The shared workflow runs forge's CI blocks for the stacks and components",
		"  # named here, at the release the toolchain declaration pins.",
		"  "+ValidateJob+":",
	)
	if skipsOwnPushRun {
		lines = append(lines,
			"    # A release validates main, so this workflow's own push run skips it.",
			"    if: "+interpolated("!("+ownPushRun+")"),
		)
	}
	lines = append(lines,
		"    uses: "+uses,
		"    permissions:",
	)
	lines = append(lines, permissionLines(validateScopes, "      ", false)...)
	// docker is what only the validation runs: the stack smoke and the image
	// builds, which the call for the main scope's caches skips.
	facts := func(call *callComponents, hooks, docker []string) []string {
		facts := []string{
			"    with:",
			"      stacks: " + yamlSingleQuoted(jsonOf(call.stacks)),
		}
		if len(call.pr) > 0 {
			facts = append(facts, "      components: "+onMainOr(jsonOf(call.main), jsonOf(call.pr)))
		}
		if len(hooks) > 0 {
			facts = append(facts, "      hooks: "+yamlSingleQuoted(jsonOf(hooks)))
		}
		facts = append(facts, docker...)
		if terraformCLI != "" {
			facts = append(facts, "      terraform-cli: "+terraformCLI)
		}
		if highest != "" {
			facts = append(facts, fmt.Sprintf("      uv-python: %q", highest))
		}
		facts = append(facts, "      runs-on: "+runners.labelsInput(runners.Jobs))
		if runners.Hooks != runners.Jobs {
			facts = append(facts, "      hooks-runs-on: "+runners.labelsInput(runners.Hooks))
		}
		if len(docker) > 0 && runners.dockerRunner() != runners.Jobs {
			facts = append(facts, "      "+DockerRunsOnInput+": "+runners.labelsInput(runners.dockerRunner()))
		}
		if caches {
			facts = append(facts, "      "+CacheRegistryInput+": "+interpolated("vars."+CacheRegistryVariable))
		}
		return facts
	}
	lines = append(lines, facts(validated, validatedHooks, dockerInputs)...)
	if fills {
		lines = append(lines,
			"",
			"  # On main, this workflow's own push run fills the main scope's cache",
			"  # archives in a call of their own. It is passed every component and hook,",
			"  # because a job kept here restores the same archives. A release calling",
			"  # this workflow skips the job, so the release never waits for them.",
			"  "+MainCachesJob+":",
			"    if: "+interpolated(ownPushRun+" && "+onMain),
			"    uses: "+uses,
			"    permissions:",
		)
		lines = append(lines, permissionLines(validateScopes, "      ", false)...)
		lines = append(lines, facts(warmed, hooks, nil)...)
		lines = append(lines, "      "+MainCachesOnlyInput+": true")
	}

	// A call's outputs exist only once every job in it ends. So a job that
	// reads the shared already-passed job's verdict waits for the whole
	// validation. The caller's own copy of that job gives the same verdict
	// early, and each after: job starts beside the validation behind it.
	allSection, hasAfterAll := customSections["after:all"]
	if hasAfterAll || len(afterJobs) > 0 {
		keys := "''"
		if !runners.Jobs.IsSelfHosted() || !runners.Hooks.IsSelfHosted() {
			keys = "'" + hostedCacheKeyFiles + "'"
		}
		passed, err := alreadyPassedLines(blocksFS, manifest, string(runners.runsOn(runners.Hooks)), filepath.Base(WorkflowPath), keys, callerAlreadyPassedRuns(skipsOwnPushRun))
		if err != nil {
			return "", err
		}
		lines = append(lines, passed...)
	}
	lines = append(lines, keptLines...)

	// A custom section is the repo's own apart from its pins, which a version
	// bump would otherwise leave behind in every one naming a declared action,
	// and its jobs' guard, without which a draft or a passed tree runs them.
	if hasAfterAll {
		lines = append(lines, "", guardCustomJobs(manifest.ApplyWorkflowPins(allSection), besideValidateTerms(skipsOwnPushRun)...))
	}

	lines = append(lines, "")
	workflow := strings.Join(lines, "\n")
	if missing := toolchain.Unpinned(workflow); len(missing) > 0 {
		return "", fmt.Errorf("the versions file pins nothing for these:%s", toolchain.UnpinnedList(missing))
	}
	if fresh := toolchain.FreshResolves(workflow); len(fresh) > 0 {
		return "", fmt.Errorf("fetched at no release, so every run takes the newest: %s", strings.Join(fresh, ", "))
	}
	return workflow, nil
}

// declare reads each component's blocks: its category's setup and checks, by
// the category that lints the stack, as its pre-commit hooks are. A node
// component carries the vue block's hooks, and needs node for them.
func declare(blocksFS fs.FS, components []config.Component) ([]declaredComponent, error) {
	declared := make([]declaredComponent, 0, len(components))
	for _, component := range components {
		c := declaredComponent{Component: component, category: precommit.StackToCategory(component.Stack)}
		var err error
		if c.terraformBinary, err = component.TerraformBinary(); err != nil {
			return nil, err
		}
		if c.setup, err = loadBlock(blocksFS, setupBlockFor(c.category, c.terraformBinary)); err != nil {
			return nil, err
		}
		if c.checks, err = loadBlock(blocksFS, c.category); err != nil {
			return nil, err
		}
		c.checks = withTerraformBinary(c.checks, c.terraformBinary)
		declared = append(declared, c)
	}
	return declared, nil
}

// keptInCaller names, by JobName, each component whose job or floors job holds
// a before: section, which keeps that component's jobs in the caller. The
// section sets up what the job's own steps need, and no input of the shared
// workflow carries steps.
func keptInCaller(declared []declaredComponent, customSections map[string]string) map[string]bool {
	kept := map[string]bool{}
	for _, c := range declared {
		if c.checks == "" {
			continue
		}
		if slices.ContainsFunc(componentJobs(c), func(job string) bool {
			_, before := customSections["before:"+job]
			return before
		}) {
			kept[JobName(c.Component)] = true
		}
	}
	return kept
}

// componentJobs is each job id a component's checks run in: its own, and a
// python component's floors job.
func componentJobs(c declaredComponent) []string {
	jobs := []string{JobName(c.Component)}
	if c.category == config.StackPython {
		jobs = append(jobs, FloorsJobName(c.Component))
	}
	return jobs
}

// hooksStayInCaller reports whether the hooks job stays whole in the caller. A
// before:hooks section keeps it, as a component's keeps that component's job.
// So does a kept component whose setup the shared hooks job would not run for
// it. That job sets a stack up only where the call passes a component of the
// stack, and runs a step pinned to {{dir}} only in each passed component's
// directory.
func hooksStayInCaller(declared []declaredComponent, kept map[string]bool, customSections map[string]string) bool {
	if _, before := customSections["before:"+HooksJob]; before {
		return true
	}
	for _, c := range declared {
		if !kept[JobName(c.Component)] || c.setup == "" {
			continue
		}
		if strings.Contains(c.setup, `working-directory: "{{dir}}"`) {
			return true
		}
		if !slices.ContainsFunc(declared, func(other declaredComponent) bool {
			return other.category == c.category && !kept[JobName(other.Component)]
		}) {
			return true
		}
	}
	return false
}

// AfterJobName is the caller's job that runs the after: section of job, a
// generated job that the shared workflow runs. It follows the validate job.
func AfterJobName(job string) string {
	return "after-" + job
}

// sectionDescriptionRE matches a custom section's marker line, capturing the
// description after its dash.
var sectionDescriptionRE = regexp.MustCompile(`^\s*# > custom:\S+ - (.+?)\s*$`)

// sectionTitle is an after: section's job name in the run's listing: the
// description its marker carries, or, where it carries none, the steps after
// jobTitle, the generated job's name.
func sectionTitle(section, jobTitle string) string {
	first, _, _ := strings.Cut(section, "\n")
	if m := sectionDescriptionRE.FindStringSubmatch(first); m != nil {
		return m[1]
	}
	return "Steps after " + jobTitle
}

// pythonTestStep names the step of the python block, and of the floors block,
// that runs the tests. Every step ahead of it puts the environment the tests
// run in in place.
const pythonTestStep = "Test"

// sectionSetup is what the job of job's after: section sets up before the
// section's steps, which were written to follow job, one of c's: the stack's
// setup, or, for python, whose blocks install their own tools, every step of
// job's own block ahead of the tests.
func sectionSetup(blocksFS fs.FS, c declaredComponent, job string, own Runner) (string, error) {
	if c.setup != "" {
		return applyGoCache(stripDescription(c.setup), c.Dir, []string{c.Dir}, own), nil
	}
	if c.category != config.StackPython {
		return "", nil
	}
	name, block := c.category, c.checks
	if job == FloorsJobName(c.Component) {
		floors, err := loadBlock(blocksFS, pythonFloorsBlock)
		if err != nil {
			return "", err
		}
		name, block = pythonFloorsBlock, floors
	}
	setup, err := stepsBefore(stripDescription(block), pythonTestStep)
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", name, err)
	}
	return setup, nil
}

// categoriesOf is each declared component's category once, in declaration
// order.
func categoriesOf(declared []declaredComponent) []string {
	var categories []string
	for _, c := range declared {
		if !slices.Contains(categories, c.category) {
			categories = append(categories, c.category)
		}
	}
	return categories
}

// buildsGo reports whether a job restoring tools builds Go, which it does where
// it reads Go's build cache.
func buildsGo(tools []cachedTool) bool {
	return slices.ContainsFunc(tools, func(tool cachedTool) bool { return tool.name == "go-build" })
}

// onMainOr is an input's YAML value: pr as a single-quoted string, or, where
// main differs, an expression choosing main on main and pr everywhere else.
func onMainOr(main, pr string) string {
	if main == pr {
		return yamlSingleQuoted(pr)
	}
	return fmt.Sprintf("${{ github.ref == 'refs/heads/main' && %s || %s }}", yamlSingleQuoted(main), yamlSingleQuoted(pr))
}

// jsonOf is value as compact JSON, with no HTML escaping, as an input of the
// shared workflow reads it.
func jsonOf(value any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(out.String(), "\n")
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
		return label == "self-hosted" || slices.Contains(jobLabels, label) || namesAScaleSet(label)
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
// not have, sorted. Generate renders a section beside its job, or an after:
// section in the job AfterJobName names, so one whose job is gone would be
// dropped by the next regeneration, with nothing said.
func OrphanedSections(customSections map[string]string, workflow string) []string {
	jobs := make(map[string]bool)
	for _, line := range strings.Split(workflow, "\n") {
		if match := precommit.JobHeader.FindStringSubmatch(line); match != nil {
			jobs[match[1]] = true
		}
	}
	var orphaned []string
	for key := range customSections {
		kind, job, _ := strings.Cut(key, ":")
		if job != "all" && !jobs[job] && (kind != "after" || !jobs[AfterJobName(job)]) {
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
	// restores are the main scope's cache restores, run right after checkout,
	// so a before: section's tools read the restored caches too.
	restores string
	// trimGoPaths builds Go with goBuildFlags, as the shared workflow does, so
	// the job's build keys match the main scope's go-build archive.
	trimGoPaths bool
	// afterJob names the generated job whose after: section this job runs,
	// behind the validate job that runs the generated job. It is "" for a job
	// the caller keeps whole.
	afterJob string
	// skipsOwnPushRun holds where the validate job skips the workflow's own
	// push run, which only fills the main scope's caches.
	skipsOwnPushRun bool
}

// callerJob is a job the caller keeps whole, with the runner it takes.
type callerJob struct {
	workflowJob
	runner Runner
}

// render is the job's lines as the caller keeps it, custom sections included.
// runner is the job's own runner, and runs-on carries runners.runsOn of it.
//
// A job the caller keeps whole runs beside the validate job, so it skips a
// draft's run, and the run that the validate job skips. A job holding another
// job's after: section runs beside the validate job too, under the guard an
// after:all job takes, so it skips a draft, a push whose tree already passed,
// and the run that the validate job skips. The section reads no output of the
// validation. Every job but an after:all one has a cancel job, so a failure
// stops the jobs beside it.
func (j workflowJob) render(manifest *toolchain.Toolchain, customSections map[string]string, runner Runner, runners Runners) []string {
	lines := []string{"", fmt.Sprintf("  %s:", j.name)}
	if j.title != "" {
		lines = append(lines, fmt.Sprintf("    name: %q", j.title))
	}
	if j.afterJob != "" {
		lines = append(lines, "    if: "+guardBehind(AlreadyPassedJob, nil, "", besideValidateTerms(j.skipsOwnPushRun)...), "    needs: "+AlreadyPassedJob)
	} else {
		guard := DraftGuard
		if j.skipsOwnPushRun {
			guard = "(" + DraftGuard + ") && !(" + ownPushRun + ")"
		}
		lines = append(lines, "    if: ${{ "+guard+" }}")
	}
	lines = append(lines, fmt.Sprintf("    runs-on: %s", runners.runsOn(runner)))
	if j.dir != "" && j.dir != "." {
		lines = append(lines, "    defaults:", "      run:", fmt.Sprintf("        working-directory: %s", j.dir))
	}
	var env []string
	if j.uvPython != "" {
		env = append(env, fmt.Sprintf("      UV_PYTHON: %q", j.uvPython))
	}
	if j.trimGoPaths {
		env = append(env, "      GOFLAGS: "+goBuildFlags)
	}
	if len(env) > 0 {
		lines = append(append(lines, "    env:"), env...)
	}
	lines = append(lines, "    steps:")

	// Checkout comes first, then the restores, then before:<job>. "Before"
	// means before the job's own steps, not before the repo exists: a repo can
	// decrypt its test secrets out of secrets/ in one of these, which cannot
	// work against a workspace that has not been checked out. Nothing has
	// wanted to run ahead of checkout.
	lines = append(lines, "", fillDir(indentComment(manifest.ApplyAll(j.checkout)), pathOf(j.dir)))
	if j.restores != "" {
		lines = append(lines, "", j.restores)
	}
	if j.repeated != "" {
		lines = append(lines, "", manifest.ApplyWorkflowPins(j.repeated))
	}
	if section, ok := customSections["before:"+j.name]; ok {
		lines = append(lines, "", manifest.ApplyWorkflowPins(section))
	}
	if j.block != "" {
		lines = append(lines, "", fmt.Sprintf("      # generated:%s", j.name), fillDir(indentComment(manifest.ApplyAll(j.block)), pathOf(j.dir)))
	}
	sectionOf := j.name
	if j.afterJob != "" {
		sectionOf = j.afterJob
	}
	if section, ok := customSections["after:"+sectionOf]; ok {
		lines = append(lines, "", manifest.ApplyWorkflowPins(section))
	}
	return append(lines, cancelJobLines(j.name, string(runners.runsOn(runners.Hooks)))...)
}

// besideValidateTerms are forge's terms in the guard of a job that runs beside
// the validate job behind the caller's AlreadyPassedJob. Where the validate job
// skips the workflow's own push run, which only fills the main scope's caches,
// such a job skips it too.
func besideValidateTerms(skipsOwnPushRun bool) []string {
	if !skipsOwnPushRun {
		return nil
	}
	return []string{"!(" + ownPushRun + ")"}
}

// callerAlreadyPassedRuns is the `if:` of the caller's AlreadyPassedJob. It
// runs on a push, and skips the workflow's own push run where the validate job
// skips it.
func callerAlreadyPassedRuns(skipsOwnPushRun bool) string {
	runs := "github.event_name == 'push'"
	if skipsOwnPushRun {
		runs += " && !(" + ownPushRun + ")"
	}
	return runs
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
//
// runs is the job's `if:`. It holds on a push, because a pull request's run
// tests its own tree.
func alreadyPassedLines(blocksFS fs.FS, manifest *toolchain.Toolchain, runsOn, workflowFile, cacheKeyFiles, runs string) ([]string, error) {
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
		"{{maincachesjob}}", MainCachesJob,
	).Replace(stripDescription(block))
	lines := []string{
		"",
		fmt.Sprintf("  %s:", AlreadyPassedJob),
		fmt.Sprintf("    name: %q", title),
		"    if: " + runs,
		"    runs-on: " + runsOn,
		"    timeout-minutes: 5",
		"    permissions:",
		"      # The find step lists this workflow's earlier runs and their jobs.",
	}
	lines = append(lines, permissionLines(gitHubTokenScopes, "      ", true)...)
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
// package-lock.json, setup-uv's on its default cache-dependency-glob, and the
// swift job's SwiftPM clones on Package.resolved. A
// pull request's run saves its caches under its own ref, which no other pull
// request restores from. So a push that changes one of these files runs every
// job, and its run saves the new key on the default branch. A self-hosted
// runner keeps no such cache: its caches are its node's, or the cache
// registry's archives that main's own run writes. So there every push may
// skip.
const hostedCacheKeyFiles = `(^|/)(\.pre-commit-config\.yaml|go\.sum|package-lock\.json|Package\.resolved|uv\.lock|pyproject\.toml|[^/]*(requirements|constraints)[^/]*\.(txt|in)|[^/]*\.py\.lock)$`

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

// HooksToRun lists every hook in the config at the pre-commit stage, by id,
// whether a standard block or the repo's own custom section put it there. It
// leaves out each id under the config's `ci: skip`, as pre-commit.ci does. That
// is where a repo names a hook that needs a workstation, such as one that drives
// an editor or a local stack. It also names a hook that runs a suite one of the
// repo's stack jobs runs in full, such as a pytest hook beside the python job.
// Generate drops from the list each standard hook runInFullByStackJob names for
// a stack job it emits.
//
// A hook off the pre-commit stage grades something a pushed tree does not
// carry, such as a commit message. A hook in answersFromTheBox runs only at
// commit.
//
// By id rather than by Selector, because `pre-commit run <id>` also runs every
// hook carrying that id under an alias, and all of them are wanted.
func HooksToRun(preCommitConfig string) ([]string, error) {
	declared, err := precommit.ReadDeclared(preCommitConfig)
	if err != nil {
		return nil, fmt.Errorf("reading the hooks in %s: %w", precommit.ConfigPath, err)
	}
	var hooks []string
	for _, hook := range declared.Hooks {
		if !declared.RunsAt(hook, "pre-commit") || slices.Contains(answersFromTheBox, hook.ID) || slices.Contains(declared.CISkip, hook.ID) {
			continue
		}
		if !slices.Contains(hooks, hook.ID) {
			hooks = append(hooks, hook.ID)
		}
	}
	return hooks, nil
}

// joinSteps is one job's steps from several blocks, a blank line apart.
func joinSteps(blocks ...string) string {
	return strings.Join(slices.DeleteFunc(blocks, func(block string) bool { return block == "" }), "\n\n")
}

// hookPlaceholder marks the hooks block's step that becomes one step per hook.
const hookPlaceholder = "{{hook}}"

// stepsAheadOfHooks is every step of the hooks block ahead of the one naming
// hookPlaceholder: all that the hooks job sets up before it runs a hook.
func stepsAheadOfHooks(block string) (string, error) {
	before, _, ok := splitAtStep(block, func(line string) bool { return strings.Contains(line, hookPlaceholder) })
	if !ok {
		return "", fmt.Errorf("the %s block has no step naming %s", HooksJob, hookPlaceholder)
	}
	return before, nil
}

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
