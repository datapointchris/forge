package ci

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/toolchain"
)

// SharedWorkflowsRepo is the repository, as owner/name, that holds the
// workflows other repositories call. The shared-validate die writes
// SharedValidatePath there and nowhere else.
const SharedWorkflowsRepo = "datapointchris/reusable-workflows"

// SharedValidatePath is where the shared validation workflow lands in
// SharedWorkflowsRepo. A repository's validate.yml can call it, passing its
// stacks, components, hooks and runner labels as inputs.
const SharedValidatePath = ".github/workflows/validate-stacks.yml"

// sharedInput is one input of the shared workflow. Every input but a boolean
// is a string, because a workflow_call input holds no list or object, so a
// list arrives as JSON and each job reads it with fromJSON. A boolean defaults
// to false.
type sharedInput struct {
	name, description, defaultValue string
	required, boolean               bool
}

// callerWorkflowFile is the input naming the caller's own workflow file.
const callerWorkflowFile = "caller-workflow-file"

// The inputs that carry a repo's DockerChecks, and the labels their jobs run
// on.
const (
	StackSmokeInput   = "stack-smoke"
	ImageBuildsInput  = "image-builds"
	DockerRunsOnInput = "docker-runs-on"
)

// StackSmokeJob names the job that brings the caller's dev stack up and
// drives it, and the block it is built from.
const StackSmokeJob = "stack-smoke"

// ImageBuildJob names the job that builds each image the caller's release
// builds, without a push.
const ImageBuildJob = "image-build"

// imageBuildDefaultPlatforms is image-build.yml's own default platforms. A
// called workflow reads an input passed empty as empty, so ImageBuildJob
// passes the default where the release job names no platforms.
const imageBuildDefaultPlatforms = "linux/amd64"

// Conditions and runners the DockerChecks jobs share. A caller that leaves
// image-builds at its default, or empties it, names no image.
const (
	stackSmokeGiven  = "inputs." + StackSmokeInput + " != ''"
	imageBuildsGiven = "inputs." + ImageBuildsInput + " != '' && inputs." + ImageBuildsInput + " != '[]'"
	dockerRunsOn     = "inputs." + DockerRunsOnInput + " || inputs.runs-on"
)

// sharedInputs are the shared workflow's inputs, in the order a caller writes
// them. Each carries a fact that Generate takes from the registry or the repo.
// stacks lists every stack the blocks know, jobs those that run a job of
// their own, and setups those that set themselves up in the hooks job.
func sharedInputs(stacks, jobs, setups []string) []sharedInput {
	return []sharedInput{
		{name: "stacks", required: true, description: `The repo's stacks as a JSON array, each named by the block category that lints it, among ` + listed(stacks) + `. ` + listed(jobs) + ` each run a job. ` + listed(setups) + ` set themselves up in the hooks job.`},
		{name: "components", defaultValue: "{}", description: `A JSON object keyed by stack. Each value lists that stack's components, each as {"dir": ".", "runs-on": [...], "uv-python": "3.13"}. dir is the component's directory from the repo root, "." at the root. runs-on is the component's own labels, in place of the runs-on input. uv-python is a python component's own Python, in place of the uv-python input. A component listed twice with different runs-on runs on each, as a swift package runs on macOS and Linux.`},
		{name: "hooks", defaultValue: "[]", description: `The pre-commit hook ids the hooks job runs, as a JSON array. The hooks job is skipped where it is empty.`},
		{name: StackSmokeInput, defaultValue: "", description: `The dev stack the ` + StackSmokeJob + ` job drives, as a JSON object: {"compose-file": "docker-compose.dev.yml", "env-files": "tests/testing.env", "command": "curl -fsS http://localhost:8080/", "playwright": "web"}. compose-file is the stack's compose file from the repo root, which docker compose up --build --wait starts. env-files lists the env files that docker compose reads, from the repo root and separated by commas, as COMPOSE_ENV_FILES takes them. command runs under bash from the repo root once every service is healthy. playwright is the directory holding a Playwright project. Its suite runs in Playwright's image at the release that the directory's package-lock.json locks, or the workspace root's where the directory has none. Each of command and playwright runs where it is given, in that order. Empty runs no stack smoke.`},
		{name: ImageBuildsInput, defaultValue: "[]", description: `Images the caller's release builds, as a JSON array, each built without a push by ` + ImageBuildWorkflow + `, the release a release job calls: {"image": "ghcr.io/<owner>/<name>", "context": ".", "file": "Dockerfile", "target": "production", "platforms": "linux/amd64", "cache-ref": "ghcr.io/<owner>/<name>:buildcache", "build-args": "NAME=value"}. image is the registry path the release pushes to, whose layer cache the build reads. The other keys are image-build.yml's inputs, with one NAME=value a line in build-args. platforms defaults to ` + imageBuildDefaultPlatforms + `, as image-build.yml's does. The ` + ImageBuildJob + ` job is skipped where it is empty.`},
		{name: "terraform-cli", defaultValue: "terraform", description: `The binary the terraform job and the terraform hooks run: terraform, or tofu for OpenTofu.`},
		{name: "uv-python", defaultValue: "", description: `The Python uv runs on in every job, the highest requires-python floor among the python components. Empty leaves uv to choose.`},
		{name: "runs-on", required: true, description: `The labels every job runs on as a JSON array, unless a component or hooks-runs-on names its own.`},
		{name: "hooks-runs-on", defaultValue: "", description: `The labels as a JSON array for the jobs that start no container: already-passed, hooks, added-findings, ` + WarmMainCachesJob + `, ` + SaveMainCachesJob + ` and each cancel job. Empty takes runs-on.`},
		{name: DockerRunsOnInput, defaultValue: "", description: `The labels as a JSON array for the jobs that need a Docker daemon: ` + StackSmokeJob + ` and ` + ImageBuildJob + `. Empty takes runs-on.`},
		{name: CacheRegistryInput, defaultValue: "", description: `The registry holding the repo's CI cache archives, as host:port over plain HTTP, or with https:// for TLS. Each job whose tools keep a cache restores the main scope's archive of it, and a call setting ` + MainCachesOnlyInput + ` writes those archives on main. Empty restores and saves nothing, as on a hosted runner.`},
		{name: MainCachesOnlyInput, boolean: true, description: `true runs ` + WarmMainCachesJob + ` and ` + SaveMainCachesJob + `, which fill the main scope's cache archives on main and push them to ` + CacheRegistryInput + `, and no other job. false runs every validation job and neither of those, so a release behind the validation never waits for the caches.`},
		{name: callerWorkflowFile, defaultValue: filepath.Base(WorkflowPath), description: `The caller's own file name under ` + filepath.Dir(WorkflowPath) + `. A push skips every job only where a pull request's run of that workflow passed the same tree, and only that workflow's own pull request runs cancel each other. A caller whose pull request runs are not these jobs, such as a fixture, names its own file, so no other workflow's run vouches for it.`},
	}
}

// listed is items as prose: "a", "a and b", or "a, b, and c".
func listed(items []string) string {
	switch len(items) {
	case 0:
		return "none"
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// stackBlocks reads from the blocks which stacks the shared workflow serves,
// each in its blocks' order, as Generate decides it for a component. A stack
// runs a job of its own where its category's checks block is not empty, and
// sets itself up in the hooks job where its category has a setup block.
// stacks holds both, once each.
func stackBlocks(blocksFS fs.FS) (stacks, jobs, setups []string, err error) {
	categories := map[string]bool{}
	for _, stack := range config.Stacks {
		categories[precommit.StackToCategory(stack)] = true
	}
	err = fs.WalkDir(blocksFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := precommit.BlockName(path)
		if category, isSetup := strings.CutSuffix(name, SetupSuffix); isSetup && categories[category] {
			setups = append(setups, category)
			if !slices.Contains(stacks, category) {
				stacks = append(stacks, category)
			}
			return nil
		}
		if !categories[name] {
			return nil
		}
		checks, err := loadBlock(blocksFS, name)
		if err != nil || checks == "" {
			return err
		}
		jobs = append(jobs, name)
		if !slices.Contains(stacks, name) {
			stacks = append(stacks, name)
		}
		return nil
	})
	return stacks, jobs, setups, err
}

// Expressions the shared workflow's jobs share. A component's job runs on its
// own labels where it names them. The jobs that start no container run on
// hooks-runs-on where the caller names it.
const (
	componentRunsOn   = "matrix.component.runs-on || fromJSON(inputs.runs-on)"
	noContainerRunsOn = "fromJSON(inputs.hooks-runs-on || inputs.runs-on)"
	// terraformCLI is terraform or tofu, and never any other text, because it
	// is written into a run line.
	terraformCLI = "inputs.terraform-cli == '" + config.OpenTofu + "' && '" + config.OpenTofu + "' || 'terraform'"
)

var (
	// sharedOwnPullRequestRun holds where the caller runs for a pull request
	// itself. Inside a called workflow every github value is the caller's,
	// workflow_ref included, so a release or another caller never matches.
	sharedOwnPullRequestRun = "github.event_name == 'pull_request' && contains(github.workflow_ref, format('/" + filepath.Dir(WorkflowPath) + "/{0}@', inputs." + callerWorkflowFile + "))"
	// componentDir is a matrix entry's directory.
	componentDir = directory{path: "matrix.component.dir", expression: true}
)

// declares is the condition that holds where the caller declares stack.
func declares(stack string) string {
	return "contains(fromJSON(inputs.stacks), '" + stack + "')"
}

// componentsOf is the expression for stack's list of components.
func componentsOf(stack string) string {
	return "fromJSON(inputs.components)." + stack
}

// hosted is the condition that holds where labels, an expression, name no
// self-hosted runner. A hosted runner starts empty and reaches no private
// registry, so only there does a job restore an actions/cache archive.
func hosted(labels string) string {
	return "!contains(" + labels + ", 'self-hosted')"
}

func interpolated(expression string) string {
	return "${{ " + expression + " }}"
}

// GenerateSharedValidate renders the standard CI blocks once, as a workflow
// that a repository's validate.yml can call with its own facts as inputs.
//
// Generate renders the same blocks into one repository's validate.yml, with
// that repository's facts written in. Here each fact is an input: a stack's
// job runs where the caller declares the stack, and a matrix over the stack's
// components gives each component the job Generate writes for it. A custom
// section has no input, so the caller keeps a job holding a before: section,
// and runs an after: section in a job of its own.
//
// Inside a called workflow every github value is the caller's. So
// already-passed, the cancel jobs, the draft guard and the concurrency keys
// work here as they do in validate.yml, once they name the caller's file.
func GenerateSharedValidate(blocksFS fs.FS, manifest *toolchain.Toolchain) (string, error) {
	stacks, jobs, setups, err := stackBlocks(blocksFS)
	if err != nil {
		return "", err
	}
	checkout, err := loadBlock(blocksFS, "checkout")
	if err != nil {
		return "", err
	}
	checkout = indentComment(manifest.ApplyAll(stripDescription(checkout)))

	lines := []string{
		manifest.Stamp(),
		"name: Validate stacks",
		"",
		"# forge renders this file from its CI blocks, the blocks each repository's",
		"# validate.yml was rendered from, and a hand edit is lost on the next render.",
		"# A repository's validate.yml can call it, passing its stacks, components,",
		"# hooks and runner labels. Each job names the permissions it uses, and the",
		"# calling job grants their union: contents: read, actions: write,",
		"# id-token: write and packages: read.",
		"on:",
		"  workflow_call:",
		"    inputs:",
	}
	for _, input := range sharedInputs(stacks, jobs, setups) {
		kind, defaultValue := "string", fmt.Sprintf("%q", input.defaultValue)
		if input.boolean {
			kind, defaultValue = "boolean", "false"
		}
		lines = append(lines,
			"      "+input.name+":",
			fmt.Sprintf("        description: %q", input.description),
			"        type: "+kind,
			fmt.Sprintf("        required: %t", input.required),
		)
		if !input.required {
			lines = append(lines, "        default: "+defaultValue)
		}
	}
	lines = append(lines,
		"    outputs:",
		"      passed:",
		fmt.Sprintf("        description: %q", "true where a run of the caller's workflow already passed the pushed tree, so every job here skipped. A caller's own job behind this workflow skips there too."),
		"        value: "+interpolated("jobs."+AlreadyPassedJob+".outputs.passed"),
		"",
	)
	lines = append(lines, concurrencyFor(sharedOwnPullRequestRun)...)
	lines = append(lines,
		"",
		"permissions:",
	)
	lines = append(lines, permissionLines(workflowScopes, "  ", false)...)
	lines = append(lines,
		"",
		"# uv runs on the caller's Python floor, and uv reads an empty value as unset.",
		"# Every Go build is trimmed, as fleet's run pods build, so a pod restoring this",
		"# workflow's Go build cache finds the same build keys.",
		"env:",
		"  UV_PYTHON: "+interpolated("inputs.uv-python"),
		"  GOFLAGS: "+goBuildFlags,
		"",
		"jobs:",
	)

	keys := interpolated(hosted("fromJSON(inputs.runs-on)") + " && '" + hostedCacheKeyFiles + "' || ''")
	passed, err := alreadyPassedLines(blocksFS, manifest, interpolated(noContainerRunsOn), interpolated("inputs."+callerWorkflowFile), keys, alreadyPassedRuns)
	if err != nil {
		return "", err
	}
	lines = append(lines, passed...)

	for _, stack := range jobs {
		stackJobs, err := sharedStackJobs(blocksFS, manifest, checkout, stack)
		if err != nil {
			return "", err
		}
		lines = append(lines, stackJobs...)
	}

	hooks, err := sharedHooksJob(blocksFS, manifest, checkout, setups)
	if err != nil {
		return "", err
	}
	lines = append(lines, hooks...)

	smoke, err := sharedStackSmokeJob(blocksFS, manifest, checkout)
	if err != nil {
		return "", err
	}
	lines = append(lines, smoke...)
	lines = append(lines, sharedImageBuildJob()...)

	gate, err := loadBlock(blocksFS, AddedFindingsJob)
	if err != nil {
		return "", err
	}
	if gate == "" {
		return "", fmt.Errorf("no %s block, which every repository's validation runs", AddedFindingsJob)
	}
	lines = append(lines, noContainerJob(AddedFindingsJob, blockTitle(gate), "", checkout, indentComment(manifest.ApplyAll(stripDescription(gate))))...)

	saves, err := mainCacheJobs(blocksFS, manifest, checkout)
	if err != nil {
		return "", err
	}
	lines = append(lines, saves...)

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

// sharedStackJobs is stack's job and its cancel job, with the python floors
// job and its cancel job after python's.
func sharedStackJobs(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout, stack string) ([]string, error) {
	checks, err := loadBlock(blocksFS, stack)
	if err != nil {
		return nil, err
	}
	setup, err := componentSetup(blocksFS, stack)
	if err != nil {
		return nil, err
	}
	restores, err := cacheRestoreSteps(blocksFS, stackCaches[stack])
	if err != nil {
		return nil, err
	}
	block := joinSteps(restores, setup, withTerraformBinary(stripDescription(checks), interpolated(terraformCLI)))
	lines := matrixJob(stack, blockTitle(checks), stack, checkout, renderForComponent(manifest, block))
	if stack != config.StackPython {
		return lines, nil
	}
	floors, err := loadBlock(blocksFS, pythonFloorsBlock)
	if err != nil {
		return nil, err
	}
	if floors == "" {
		return nil, fmt.Errorf("no %s block to test the python components at their dependency floors in", pythonFloorsBlock)
	}
	return append(lines, matrixJob(stack+"-floors", blockTitle(floors), stack, checkout, renderForComponent(manifest, joinSteps(restores, stripDescription(floors))))...), nil
}

// componentSetup is the setup a stack's own job opens with. A terraform job
// carries both binaries' setups, and terraform-cli picks the one that runs.
func componentSetup(blocksFS fs.FS, stack string) (string, error) {
	if stack != config.StackTerraform {
		setup, err := loadBlock(blocksFS, setupBlockFor(stack, ""))
		return stripDescription(setup), err
	}
	return terraformSetups(blocksFS, "")
}

// terraformSetups is the setup block each terraform binary takes, as
// setupBlockFor names it, each run only where terraform-cli names its binary,
// and each joined to also where it is not "".
func terraformSetups(blocksFS fs.FS, also string) (string, error) {
	var setups []string
	for _, binary := range []struct{ name, condition string }{
		{"terraform", "inputs.terraform-cli != '" + config.OpenTofu + "'"},
		{config.OpenTofu, "inputs.terraform-cli == '" + config.OpenTofu + "'"},
	} {
		name := setupBlockFor(config.StackTerraform, binary.name)
		setup, err := loadBlock(blocksFS, name)
		if err != nil {
			return "", err
		}
		condition := binary.condition
		if also != "" {
			condition = also + " && " + condition
		}
		conditioned, err := withStepCondition(stripDescription(setup), condition)
		if err != nil {
			return "", fmt.Errorf("the %s block: %w", name, err)
		}
		setups = append(setups, conditioned)
	}
	return joinSteps(setups...), nil
}

// renderForComponent fills a block's placeholders for the component its
// matrix entry names.
func renderForComponent(manifest *toolchain.Toolchain, block string) string {
	block = fillDir(block, componentDir)
	block = fillGoCache(block, interpolated(hosted(componentRunsOn)), func(string) string {
		return fmt.Sprintf("%q", interpolated(componentDir.path)+"/go.sum")
	})
	return indentComment(manifest.ApplyAll(block))
}

// stacksOnSeveralRunners are the stacks whose component may be listed once
// per runner. A swift package's tests run on macOS and on Linux, so each of
// its jobs is named with its runner.
var stacksOnSeveralRunners = []string{config.StackSwift}

// matrixJob is a stack job run once per component in a matrix, and its cancel
// job. Each entry is named as Generate names the component's own job, and in
// stacksOnSeveralRunners with its runner after that.
func matrixJob(id, title, stack, checkout, steps string) []string {
	name := jobTitle(title, componentDir)
	if slices.Contains(stacksOnSeveralRunners, stack) {
		name += " on " + interpolated("join("+componentRunsOn+", ', ')")
	}
	lines := []string{
		"",
		fmt.Sprintf("  %s:", id),
		fmt.Sprintf("    name: %q", name),
		"    if: " + jobGuard(nil, declares(stack)),
		"    needs: " + AlreadyPassedJob,
		"    runs-on: " + interpolated(componentRunsOn),
		"    permissions:",
	}
	lines = append(lines, permissionLines(workflowScopes, "      ", false)...)
	lines = append(lines,
		"    strategy:",
		"      matrix:",
		"        component: "+interpolated(componentsOf(stack)),
		"    defaults:",
		"      run:",
		"        working-directory: "+interpolated(componentDir.path),
	)
	if stack == config.StackPython {
		lines = append(lines, "    env:", "      UV_PYTHON: "+interpolated("matrix.component.uv-python || inputs.uv-python"))
	}
	lines = append(lines,
		"    steps:",
		"",
		checkout,
		"",
		"      # generated:"+id,
		steps,
	)
	return append(lines, cancelJobLines(id, interpolated(noContainerRunsOn))...)
}

// noContainerJob is a job that starts no container, at the root, and its
// cancel job. It runs where own holds, or always where own is "".
func noContainerJob(id, title, own, checkout, steps string) []string {
	return rootJob(id, title, own, noContainerRunsOn, nil, checkout, steps)
}

// rootJob is a job at the root on the runner the expression runsOn names, and
// its cancel job. It runs where own holds, or always where own is "". settings
// are the job's own lines between its permissions and its steps.
func rootJob(id, title, own, runsOn string, settings []string, checkout, steps string) []string {
	lines := []string{
		"",
		fmt.Sprintf("  %s:", id),
		fmt.Sprintf("    name: %q", title),
		"    if: " + jobGuard(nil, own),
		"    needs: " + AlreadyPassedJob,
		"    runs-on: " + interpolated(runsOn),
		"    permissions:",
	}
	lines = append(lines, permissionLines(workflowScopes, "      ", false)...)
	lines = append(lines, settings...)
	lines = append(lines,
		"    steps:",
		"",
		checkout,
		"",
		"      # generated:"+id,
		steps,
	)
	return append(lines, cancelJobLines(id, interpolated(noContainerRunsOn))...)
}

// sharedStackSmokeJob brings the caller's dev stack up and drives it, on a
// runner with a Docker daemon: the docker stack's setup, which installs the
// pinned Docker Compose, then the stack smoke block. The stack-smoke input
// reaches the block's steps through the job's environment.
func sharedStackSmokeJob(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout string) ([]string, error) {
	block, err := loadBlock(blocksFS, StackSmokeJob)
	if err != nil {
		return nil, err
	}
	if block == "" {
		return nil, fmt.Errorf("no %s block for the stack smoke", StackSmokeJob)
	}
	setupName := setupBlockFor(config.StackDocker, "")
	setup, err := loadBlock(blocksFS, setupName)
	if err != nil {
		return nil, err
	}
	if setup == "" {
		return nil, fmt.Errorf("no %s block to install Docker Compose for the stack smoke", setupName)
	}
	smoke := "fromJSON(inputs." + StackSmokeInput + " || '{}')"
	settings := []string{
		"    # Each step of the block has a limit of its own. A step past its limit",
		"    # fails, and the logs still print. This limit catches the setup steps",
		"    # before Actions' six-hour default does.",
		"    timeout-minutes: 40",
		"    env:",
		"      COMPOSE_FILE: " + interpolated(smoke+".compose-file"),
		"      COMPOSE_ENV_FILES: " + interpolated(smoke+".env-files"),
		"      SMOKE_COMMAND: " + interpolated(smoke+".command"),
		"      PLAYWRIGHT_DIR: " + interpolated(smoke+".playwright"),
	}
	// The setup's comment is about the compose hooks. The block's own says what
	// the job installs and why.
	steps := indentComment(manifest.ApplyAll(joinSteps(withoutLeadingComment(stripDescription(setup)), stripDescription(block))))
	return rootJob(StackSmokeJob, blockTitle(block), stackSmokeGiven, "fromJSON("+dockerRunsOn+")", settings, checkout, steps), nil
}

// sharedImageBuildJob builds each image the caller names, in a matrix of
// image-build.yml calls with push off, and its cancel job. A call takes no
// runs-on or steps of its own, so the job is written here rather than from a
// block.
func sharedImageBuildJob() []string {
	image := func(field string) string { return interpolated("matrix.image." + field) }
	lines := []string{
		"",
		"  # Each image the caller's release builds, built without a push by the",
		"  # image-build.yml release that every release job calls. The build reads",
		"  # the layer cache the release's push wrote, and writes none.",
		"  " + ImageBuildJob + ":",
		fmt.Sprintf("    name: %q", "Image "+image("image")+", built without a push"),
		"    if: " + jobGuard(nil, imageBuildsGiven),
		"    needs: " + AlreadyPassedJob,
		"    permissions:",
	}
	lines = append(lines, permissionLines(slices.Concat(workflowScopes, imageBuildScopes), "      ", false)...)
	lines = append(lines,
		"    strategy:",
		"      matrix:",
		"        image: "+interpolated("fromJSON(inputs."+ImageBuildsInput+")"),
		"    uses: "+ImageBuildWorkflow,
		"    with:",
		"      image: "+image("image"),
		"      tags: type=raw,value=validate",
		"      runs-on: "+interpolated(dockerRunsOn),
		"      push: false",
		"      context: "+interpolated("matrix.image.context || '.'"),
		"      file: "+image("file"),
		"      target: "+image("target"),
		"      platforms: "+interpolated("matrix.image.platforms || '"+imageBuildDefaultPlatforms+"'"),
		"      cache-ref: "+image("cache-ref"),
		"      build-args: "+image("build-args"),
	)
	return append(lines, cancelJobLines(ImageBuildJob, interpolated(noContainerRunsOn))...)
}

// sharedHooksJob is the hooks job: the setup of each declared stack among
// setups, then every hook the caller names.
//
// Generate writes one step per hook. A hook list that arrives as an input
// cannot be written out as steps, so here one step runs every hook in turn,
// each in a group of the log, and names each failed hook in an annotation.
// The summary's table still lists each hook with its result and seconds. The
// hooks that call GitHub run in a second step, the only one that puts
// GITHUB_TOKEN in its environment.
func sharedHooksJob(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout string, setups []string) ([]string, error) {
	block, err := loadBlock(blocksFS, HooksJob)
	if err != nil {
		return nil, err
	}
	if block == "" {
		return nil, fmt.Errorf("no %s block for the hooks job", HooksJob)
	}
	restores, err := cacheRestoreSteps(blocksFS, hooksCaches)
	if err != nil {
		return nil, err
	}
	steps := []string{restores}
	for _, stack := range setups {
		setup, err := hookSetup(blocksFS, stack)
		if err != nil {
			return nil, err
		}
		steps = append(steps, setup)
	}
	hooks, err := eachHook(applyForgeFiles(stripDescription(block)))
	if err != nil {
		return nil, err
	}
	rendered := indentComment(manifest.ApplyAll(joinSteps(append(steps, hooks)...)))
	return noContainerJob(HooksJob, blockTitle(block), hooksGiven, checkout, rendered), nil
}

// hookSetup is stack's setup as the hooks job runs it, where the caller
// declares the stack. The hooks job has no directory of its own. A step pinned
// to a component's directory runs in each one in turn. Any other {{dir}} names
// the first component, which is the one Go's setup reads its release from.
// With GOTOOLCHAIN at auto, a module asking for a newer toolchain fetches it.
func hookSetup(blocksFS fs.FS, stack string) (string, error) {
	if stack == config.StackTerraform {
		return terraformSetups(blocksFS, declares(stack))
	}
	name := setupBlockFor(stack, "")
	setup, err := loadBlock(blocksFS, name)
	if err != nil {
		return "", err
	}
	setup, err = eachDirectory(stripDescription(setup), stack)
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", name, err)
	}
	setup = fillDir(setup, directory{path: componentsOf(stack) + "[0].dir", expression: true})
	setup = fillGoCache(setup, interpolated(hosted(noContainerRunsOn)), func(string) string {
		return interpolated("format('{0}/go.sum', join(" + componentsOf(stack) + ".*.dir, fromJSON('\"/go.sum\\n\"')))")
	})
	return withStepCondition(setup, declares(stack))
}

// stepStartRE matches the first line of a step in a block, at the indent every
// block writes its steps at.
var stepStartRE = regexp.MustCompile(`^      - `)

// withStepCondition gives each step of a block the if: condition. A step that
// has a condition of its own is refused, because joining two conditions is a
// judgment the block's author makes.
func withStepCondition(block, condition string) (string, error) {
	lines := strings.Split(block, "\n")
	var out []string
	for i, line := range lines {
		out = append(out, line)
		if !stepStartRE.MatchString(line) {
			continue
		}
		for _, rest := range lines[i+1:] {
			if stepStartRE.MatchString(rest) || strings.TrimSpace(rest) == "" {
				break
			}
			if strings.HasPrefix(rest, "        if:") {
				return "", fmt.Errorf("a step already has a condition: %s", strings.TrimSpace(line))
			}
		}
		out = append(out, "        if: "+interpolated(condition))
	}
	return strings.Join(out, "\n"), nil
}

// withAddedStepCondition gives each step of a block the if: condition. Where a
// step already has one, condition goes ahead of it, joined by &&. It is for a
// condition that every step needs before its own can matter, such as a job's
// precheck.
func withAddedStepCondition(block, condition string) string {
	lines := strings.Split(block, "\n")
	var out []string
	for i, line := range lines {
		out = append(out, line)
		if !stepStartRE.MatchString(line) {
			continue
		}
		own := -1
		for j := i + 1; j < len(lines) && !stepStartRE.MatchString(lines[j]) && strings.TrimSpace(lines[j]) != ""; j++ {
			if strings.HasPrefix(lines[j], "        if:") {
				own = j
				break
			}
		}
		if own < 0 {
			out = append(out, "        if: "+interpolated(condition))
			continue
		}
		existing := strings.TrimSpace(strings.TrimPrefix(lines[own], "        if:"))
		existing = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(existing, "${{"), "}}"))
		lines[own] = "        if: " + interpolated(joinConditions(condition, existing))
	}
	return strings.Join(out, "\n")
}

// eachDirectory rewrites each step of a setup block whose working-directory is
// {{dir}} to run its script in every one of stack's component directories in
// turn, each in a group of the log. Any other step is left as it is.
func eachDirectory(block, stack string) (string, error) {
	lines := strings.Split(block, "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		if !stepStartRE.MatchString(lines[i]) {
			out = append(out, lines[i])
			continue
		}
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" && !stepStartRE.MatchString(lines[end]) {
			end++
		}
		step := lines[i:end]
		if !slices.Contains(step, `        working-directory: "{{dir}}"`) {
			out = append(out, step...)
			i = end - 1
			continue
		}
		rewritten, err := loopOverDirectories(step, stack)
		if err != nil {
			return "", err
		}
		out = append(out, rewritten...)
		i = end - 1
	}
	return strings.Join(out, "\n"), nil
}

// loopOverDirectories is one step pinned to {{dir}}, rewritten to run its
// block script once in each of stack's component directories.
func loopOverDirectories(step []string, stack string) ([]string, error) {
	name, ok := strings.CutPrefix(step[0], "      - name: ")
	if !ok || !strings.Contains(name, "{{dir}}") {
		return nil, fmt.Errorf("a step pinned to {{dir}} names no {{dir}} on its first line: %s", step[0])
	}
	if len(step) < 3 || step[1] != `        working-directory: "{{dir}}"` || step[2] != "        run: |" {
		return nil, fmt.Errorf("the step %q holds lines between its name, working-directory and run script", name)
	}
	out := []string{
		"      - name: " + strings.ReplaceAll(name, "{{dir}}", "each "+stack+" component"),
		"        env:",
		"          COMPONENT_DIRS: " + interpolated("join("+componentsOf(stack)+".*.dir, ' ')"),
		"        run: |",
		"          for dir in $COMPONENT_DIRS; do",
		`            echo "::group::` + strings.ReplaceAll(name, "{{dir}}", "$dir") + `"`,
		`            cd "$GITHUB_WORKSPACE/$dir"`,
	}
	for _, line := range step[3:] {
		out = append(out, "  "+strings.ReplaceAll(line, "{{dir}}", "$dir"))
	}
	return append(out,
		`            echo "::endgroup::"`,
		"          done",
	), nil
}

// eachHook replaces the hooks block's step naming hookPlaceholder with two
// steps that run every hook the caller names. Each keeps the block step's
// condition, command and environment. The first runs each hook that calls no
// GitHub API, with GITHUB_TOKEN taken out of that environment as Generate
// takes it out of such a hook's step. The second runs each hook that does.
func eachHook(block string) (string, error) {
	lines := strings.Split(block, "\n")
	start := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, hookPlaceholder) })
	if start < 0 {
		return "", fmt.Errorf("the %s block has no step naming %s", HooksJob, hookPlaceholder)
	}
	end := start
	for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
		end++
	}
	var condition, command string
	for _, line := range lines[start:end] {
		if value, ok := strings.CutPrefix(line, "        if: "); ok {
			condition = bareExpression(value)
		}
		if value, ok := strings.CutPrefix(line, "        run: "); ok {
			command = strings.ReplaceAll(value, hookPlaceholder, `"$hook"`)
		}
	}
	if condition == "" || command == "" {
		return "", fmt.Errorf("the %s block's step naming %s lacks a one-line if or run", HooksJob, hookPlaceholder)
	}
	pattern := gitHubCallingHook + " | " + gitHubCallingHook + "-*"
	const hookWords = "join(fromJSON(inputs.hooks), ' ')"
	environment := func(step []string) []string {
		return append(stepEnv(step), "          HOOKS: "+interpolated(hookWords))
	}
	loop := func(skip string) []string {
		return []string{
			"        run: |",
			"          failed=()",
			"          for hook in $HOOKS; do",
			"            case $hook in " + skip + " ;; esac",
			`            echo "::group::pre-commit run $hook"`,
			"            if ! " + command + "; then",
			`              failed+=("$hook")`,
			"            fi",
			`            echo "::endgroup::"`,
			"          done",
			`          for hook in "${failed[@]}"; do`,
			`            echo "::error title=pre-commit run $hook::the $hook hook failed"`,
			"          done",
			`          [ "${#failed[@]}" -eq 0 ]`,
		}
	}
	// The block's comment above its step describes one step per hook.
	commentStart := start
	for commentStart > 0 && strings.HasPrefix(strings.TrimSpace(lines[commentStart-1]), "#") {
		commentStart--
	}
	steps := []string{
		"      # The caller names the hooks, so one step runs each in turn, in a group",
		"      # of the log, and names each failed hook in an annotation. Each runs",
		"      # whatever the hooks before it found. Only the second step puts",
		"      # GITHUB_TOKEN in its environment, for the hooks that install from",
		"      # GitHub. That is no fence: the checkout keeps the job's token in",
		"      # .git/config for every step.",
		"      - name: pre-commit run each hook",
		"        if: " + interpolated(condition),
		"        env:",
	}
	steps = append(steps, environment(withoutToken(lines[start:end]))...)
	steps = append(steps, loop(pattern+") continue")...)
	steps = append(steps,
		"",
		"      - name: pre-commit run each hook that calls GitHub",
		"        if: "+interpolated(condition+" && contains("+hookWords+", '"+gitHubCallingHook+"')"),
		"        env:",
	)
	steps = append(steps, environment(lines[start:end])...)
	steps = append(steps, loop(pattern+") ;; *) continue")...)
	return strings.Join(slices.Concat(lines[:commentStart], steps, lines[end:]), "\n"), nil
}

// stepEnv is the entries under a step's env:, as the step writes them.
func stepEnv(step []string) []string {
	at := slices.Index(step, "        env:")
	if at < 0 {
		return nil
	}
	var entries []string
	for _, line := range step[at+1:] {
		if !strings.HasPrefix(line, "          ") {
			break
		}
		entries = append(entries, line)
	}
	return entries
}

// servedStackRE finds each stack whose jobs or setup steps the shared workflow
// runs, from the guard stackGuard writes.
var servedStackRE = regexp.MustCompile(`contains\(fromJSON\(inputs\.stacks\), '([a-z0-9-]+)'\)`)

// ReleaseLacks names what caller passes its validate job, and its MainCachesJob
// where it has one, that shared does not take, where shared is the shared
// workflow at the release the caller pins: each input it does not declare, and
// each stack it runs nothing for. GitHub refuses the whole run of a caller
// passing an undeclared input, and a stack the release runs nothing for passes
// while testing nothing.
func ReleaseLacks(caller, shared string) ([]string, error) {
	var callerFile struct {
		Jobs map[string]struct {
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(caller), &callerFile); err != nil {
		return nil, fmt.Errorf("the caller does not parse: %w", err)
	}
	with := maps.Clone(callerFile.Jobs[ValidateJob].With)
	if with == nil {
		with = map[string]any{}
	}
	maps.Copy(with, callerFile.Jobs[MainCachesJob].With)
	var sharedFile struct {
		On struct {
			WorkflowCall struct {
				Inputs map[string]any `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal([]byte(shared), &sharedFile); err != nil {
		return nil, fmt.Errorf("the shared workflow does not parse: %w", err)
	}
	var lacks []string
	for _, name := range slices.Sorted(maps.Keys(with)) {
		if _, ok := sharedFile.On.WorkflowCall.Inputs[name]; !ok {
			lacks = append(lacks, "input "+name)
		}
	}
	var stacks []string
	given, _ := with["stacks"].(string)
	if err := json.Unmarshal([]byte(cmp.Or(given, "[]")), &stacks); err != nil {
		return nil, fmt.Errorf("the caller's stacks input is not a JSON list: %w", err)
	}
	served := map[string]bool{}
	for _, match := range servedStackRE.FindAllStringSubmatch(shared, -1) {
		served[match[1]] = true
	}
	for _, stack := range stacks {
		if !served[stack] {
			lacks = append(lacks, "stack "+stack)
		}
	}
	return lacks, nil
}
