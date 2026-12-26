package ci

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/toolchain"
)

// SharedWorkflowsRepo is the repository, as owner/name, that holds the
// workflows other repositories call. The shared-validate die writes
// SharedValidatePath there and nowhere else.
const SharedWorkflowsRepo = "datapointchris/reusable-workflows"

// SharedValidatePath is where the shared validation workflow lands in
// SharedWorkflowsRepo. A repository's validate.yml calls it with its own
// stacks, components, hooks and runner labels.
const SharedValidatePath = ".github/workflows/validate-stacks.yml"

// sharedInput is one input of the shared workflow. Every input is a string,
// because a workflow_call input holds no list or object, so a list arrives as
// JSON and each job reads it with fromJSON.
type sharedInput struct {
	name, description, defaultValue string
	required                        bool
}

// sharedInputs are the shared workflow's inputs, in the order a caller writes
// them. Each carries a fact that Generate takes from the registry or the repo.
var sharedInputs = []sharedInput{
	{name: "stacks", required: true, description: `The repo's stacks as a JSON array, among ` + strings.Join(sharedStacks, ", ") + `. Each with checks of its own runs a job. go, vue, terraform and docker set themselves up in the hooks job, and docker runs no job.`},
	{name: "components", defaultValue: "{}", description: `A JSON object keyed by stack. Each value lists that stack's components, each as {"dir": ".", "runs-on": [...], "uv-python": "3.13"}. dir is from the repo root. runs-on is the component's own labels, in place of the runs-on input. uv-python is a python component's own Python, in place of the uv-python input.`},
	{name: "hooks", defaultValue: "[]", description: `The pre-commit hook ids the hooks job runs, as a JSON array. The hooks job is skipped where it is empty.`},
	{name: "terraform-cli", defaultValue: "terraform", description: `The binary the terraform job and the terraform hooks run: terraform, or tofu for OpenTofu.`},
	{name: "uv-python", defaultValue: "", description: `The Python uv runs on in every job, the highest requires-python floor among the python components. Empty leaves uv to choose.`},
	{name: "runs-on", required: true, description: `The labels every job runs on as a JSON array, unless a component or hooks-runs-on names its own.`},
	{name: "hooks-runs-on", defaultValue: "", description: `The labels as a JSON array for the jobs that start no container: already-passed, hooks, added-findings and each cancel job. Empty takes runs-on.`},
}

// sharedStacks are the stacks the shared workflow knows, as the stacks input
// names them. Each is a block category.
var sharedStacks = []string{config.StackPython, config.StackGo, config.StackRust, config.StackVue, config.StackTerraform, config.StackDocker}

// sharedJobStacks are the stacks that run a job of their own, in the order the
// jobs appear, which is their blocks' order.
var sharedJobStacks = []string{config.StackPython, config.StackGo, config.StackRust, config.StackVue, config.StackTerraform}

// hookSetupStacks are the stacks whose setup the hooks job carries, in their
// blocks' order.
var hookSetupStacks = []string{config.StackGo, config.StackVue, config.StackDocker, config.StackTerraform}

// Expressions the shared workflow's jobs share. A component's job runs on its
// own labels where it names them. The jobs that start no container run on
// hooks-runs-on where the caller names it.
const (
	componentRunsOn   = "matrix.component.runs-on || fromJSON(inputs.runs-on)"
	noContainerRunsOn = "fromJSON(inputs.hooks-runs-on || inputs.runs-on)"
	componentDir      = "matrix.component.dir"
	// terraformCLI is terraform or tofu, and never any other text, because it
	// is written into a run line.
	terraformCLI = "inputs.terraform-cli == '" + config.OpenTofu + "' && '" + config.OpenTofu + "' || 'terraform'"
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
// self-hosted runner. A hosted runner starts empty, so only there does a job
// restore a cache archive.
func hosted(labels string) string {
	return "!contains(" + labels + ", 'self-hosted')"
}

func interpolated(expression string) string {
	return "${{ " + expression + " }}"
}

// GenerateSharedValidate renders the standard CI blocks once, as a workflow
// that every repository calls with its own facts as inputs.
//
// Generate renders the same blocks into one repository's validate.yml, with
// that repository's facts written in. Here each fact is an input: a stack's
// job runs where the caller declares the stack, and a matrix over the stack's
// components gives each component the job Generate writes for it. A custom
// section has no input, so the caller keeps that job.
//
// Inside a called workflow every github value is the caller's. So
// already-passed, the cancel jobs, the draft guard and the concurrency keys
// work here unchanged.
func GenerateSharedValidate(blocksFS fs.FS, manifest *toolchain.Toolchain) (string, error) {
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
		"# A repository's validate.yml calls it with its stacks, components, hooks and",
		"# runner labels. Each job names the permissions it uses, and the calling job",
		"# grants contents: read and actions: write, their union.",
		"on:",
		"  workflow_call:",
		"    inputs:",
	}
	for _, input := range sharedInputs {
		lines = append(lines,
			"      "+input.name+":",
			fmt.Sprintf("        description: %q", input.description),
			"        type: string",
			fmt.Sprintf("        required: %t", input.required),
		)
		if !input.required {
			lines = append(lines, fmt.Sprintf("        default: %q", input.defaultValue))
		}
	}
	lines = append(lines, "")
	lines = append(lines, concurrencyLines...)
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
		"  GOFLAGS: -trimpath",
		"",
		"jobs:",
	)

	keys := interpolated(hosted("fromJSON(inputs.runs-on)") + " && '" + hostedCacheKeyFiles + "' || ''")
	passed, err := alreadyPassedLines(blocksFS, manifest, interpolated(noContainerRunsOn), keys)
	if err != nil {
		return "", err
	}
	lines = append(lines, passed...)

	for _, stack := range sharedJobStacks {
		jobs, err := sharedStackJobs(blocksFS, manifest, checkout, stack)
		if err != nil {
			return "", err
		}
		lines = append(lines, jobs...)
	}

	hooks, err := sharedHooksJob(blocksFS, manifest, checkout)
	if err != nil {
		return "", err
	}
	lines = append(lines, hooks...)

	gate, err := loadBlock(blocksFS, AddedFindingsJob)
	if err != nil {
		return "", err
	}
	if gate == "" {
		return "", fmt.Errorf("no %s block, which every repository's validation runs", AddedFindingsJob)
	}
	lines = append(lines, noContainerJob(AddedFindingsJob, blockTitle(gate), "", checkout, indentComment(manifest.ApplyAll(stripDescription(gate))))...)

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

// sharedStackJobs is stack's job and its cancel job, with the python floors
// job and its cancel job after python's.
func sharedStackJobs(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout, stack string) ([]string, error) {
	checks, err := loadBlock(blocksFS, stack)
	if err != nil {
		return nil, err
	}
	if checks == "" {
		return nil, fmt.Errorf("no %s block for the %s job", stack, stack)
	}
	setup, err := componentSetup(blocksFS, stack)
	if err != nil {
		return nil, err
	}
	block := joinSteps(setup, withTerraformBinary(stripDescription(checks), interpolated(terraformCLI)))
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
	return append(lines, matrixJob(stack+"-floors", blockTitle(floors), stack, checkout, renderForComponent(manifest, stripDescription(floors)))...), nil
}

// componentSetup is the setup a stack's own job opens with. A terraform job
// carries both binaries' setups, and terraform-cli picks the one that runs.
func componentSetup(blocksFS fs.FS, stack string) (string, error) {
	if stack != config.StackTerraform {
		setup, err := loadBlock(blocksFS, stack+SetupSuffix)
		return stripDescription(setup), err
	}
	return terraformSetups(blocksFS, "")
}

// terraformSetups is the Terraform setup and the OpenTofu setup, each run only
// where terraform-cli names its binary, and each joined to also where it is
// not "".
func terraformSetups(blocksFS fs.FS, also string) (string, error) {
	var setups []string
	for _, binary := range []struct{ block, condition string }{
		{config.StackTerraform + SetupSuffix, "inputs.terraform-cli != '" + config.OpenTofu + "'"},
		{openTofuSetup, "inputs.terraform-cli == '" + config.OpenTofu + "'"},
	} {
		setup, err := loadBlock(blocksFS, binary.block)
		if err != nil {
			return "", err
		}
		condition := binary.condition
		if also != "" {
			condition = also + " && " + condition
		}
		conditioned, err := withStepCondition(stripDescription(setup), condition)
		if err != nil {
			return "", fmt.Errorf("the %s block: %w", binary.block, err)
		}
		setups = append(setups, conditioned)
	}
	return joinSteps(setups...), nil
}

// renderForComponent fills a block's placeholders for the component its
// matrix entry names. A {{dir}} inside an expression's string literal becomes
// a format() of the directory, because an expression holds no ${{ }}.
func renderForComponent(manifest *toolchain.Toolchain, block string) string {
	block = dirLiteralRE.ReplaceAllString(block, "format('{0}$1', "+componentDir+")")
	block = strings.NewReplacer(
		"{{dir}}", interpolated(componentDir),
		"{{gocache}}", interpolated(hosted(componentRunsOn)),
		"{{gosums}}", fmt.Sprintf("%q", interpolated(componentDir)+"/go.sum"),
	).Replace(block)
	return indentComment(manifest.ApplyAll(block))
}

// dirLiteralRE matches an expression string literal opening with {{dir}},
// capturing what follows it.
var dirLiteralRE = regexp.MustCompile(`'\{\{dir\}\}([^']*)'`)

// matrixJob is a stack job run once per component in a matrix, and its cancel
// job. Each entry is named as Generate names the component's own job: the
// block's title, and the directory below the root.
func matrixJob(id, title, stack, checkout, steps string) []string {
	lines := []string{
		"",
		fmt.Sprintf("  %s:", id),
		fmt.Sprintf("    name: %q", title+interpolated(componentDir+" != '.' && format(' in {0}', "+componentDir+") || ''")),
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
		"        working-directory: "+interpolated(componentDir),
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
	lines := []string{
		"",
		fmt.Sprintf("  %s:", id),
		fmt.Sprintf("    name: %q", title),
		"    if: " + jobGuard(nil, own),
		"    needs: " + AlreadyPassedJob,
		"    runs-on: " + interpolated(noContainerRunsOn),
		"    permissions:",
	}
	lines = append(lines, permissionLines(workflowScopes, "      ", false)...)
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

// sharedHooksJob is the hooks job: each declared stack's setup, then every
// hook the caller names.
//
// Generate writes one step per hook. A hook list that arrives as an input
// cannot be written out as steps, so here one step runs every hook in turn,
// each in a group of the log, and names each failed hook in an annotation.
// The summary's table still lists each hook with its result and seconds. The
// hooks that call GitHub run in a second step, which alone holds the token.
func sharedHooksJob(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout string) ([]string, error) {
	block, err := loadBlock(blocksFS, HooksJob)
	if err != nil {
		return nil, err
	}
	if block == "" {
		return nil, fmt.Errorf("no %s block for the hooks job", HooksJob)
	}
	var setups []string
	for _, stack := range hookSetupStacks {
		setup, err := hookSetup(blocksFS, stack)
		if err != nil {
			return nil, err
		}
		setups = append(setups, setup)
	}
	hooks, err := eachHook(applyForgeFiles(stripDescription(block)))
	if err != nil {
		return nil, err
	}
	steps := indentComment(manifest.ApplyAll(joinSteps(append(setups, hooks)...)))
	return noContainerJob(HooksJob, blockTitle(block), "join(fromJSON(inputs.hooks), '') != ''", checkout, steps), nil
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
	setup, err := loadBlock(blocksFS, stack+SetupSuffix)
	if err != nil {
		return "", err
	}
	if setup == "" {
		return "", fmt.Errorf("no %s%s block for the hooks job", stack, SetupSuffix)
	}
	setup, err = eachDirectory(stripDescription(setup), stack)
	if err != nil {
		return "", fmt.Errorf("the %s%s block: %w", stack, SetupSuffix, err)
	}
	first := componentsOf(stack) + "[0].dir"
	setup = dirLiteralRE.ReplaceAllString(setup, "format('{0}$1', "+first+")")
	setup = strings.NewReplacer(
		"{{dir}}", interpolated(first),
		"{{gocache}}", interpolated(hosted(noContainerRunsOn)),
		"{{gosums}}", interpolated("format('{0}/go.sum', join("+componentsOf(stack)+".*.dir, fromJSON('\"/go.sum\\n\"')))"),
	).Replace(setup)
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
// steps that run every hook the caller names. The first runs each hook that
// calls no GitHub API, and holds no token. The second runs each that does,
// with the token the block's step gives it.
func eachHook(block string) (string, error) {
	lines := strings.Split(block, "\n")
	start := -1
	for i, line := range lines {
		if strings.Contains(line, hookPlaceholder) {
			start = i
			break
		}
	}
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
	hookList := interpolated(hookWords)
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
	for start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "#") {
		start--
	}
	steps := []string{
		"      # The caller names the hooks, so one step runs each in turn, in a group",
		"      # of the log, and names each failed hook in an annotation. Each runs",
		"      # whatever the hooks before it found. GITHUB_TOKEN reaches the second",
		"      # step alone, which runs the hooks that install from GitHub.",
		"      - name: pre-commit run each hook",
		"        if: " + interpolated(condition),
		"        env:",
		"          HOOKS: " + hookList,
	}
	steps = append(steps, loop(pattern+") continue")...)
	steps = append(steps,
		"",
		"      - name: pre-commit run each hook that calls GitHub",
		"        if: "+interpolated(condition+" && contains("+hookWords+", '"+gitHubCallingHook+"')"),
		"        env:",
		"          GITHUB_TOKEN: ${{ github.token }}",
		"          HOOKS: "+hookList,
	)
	steps = append(steps, loop(pattern+") ;; *) continue")...)
	return strings.Join(append(append(lines[:start:start], steps...), lines[end:]...), "\n"), nil
}
