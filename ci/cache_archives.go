package ci

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/toolchain"
	"gopkg.in/yaml.v3"
)

// CacheRegistryInput is the shared workflow's input naming the registry that
// holds the repo's CI cache archives. Empty restores and saves nothing, as on
// a hosted runner, which reaches no private registry.
const CacheRegistryInput = "cache-registry"

// CacheRegistryVariable is the repository variable naming the homelab's
// registry, which a private repo's caller passes as CacheRegistryInput. The
// address then stays out of every committed file.
const CacheRegistryVariable = "HOMELAB_REGISTRY"

// WarmMainCachesJob is the shared workflow's job that fills, on main, every
// cache some job restores, and packs each for SaveMainCachesJob.
const WarmMainCachesJob = "warm-main-caches"

// SaveMainCachesJob is the shared workflow's job that pushes what
// WarmMainCachesJob packed as the main scope's archives, on main.
const SaveMainCachesJob = "save-main-caches"

// MainCachesOnlyInput is the shared workflow's boolean input that runs
// WarmMainCachesJob and SaveMainCachesJob and no other job. Unset, every
// validation job runs and neither of those does. So a release behind a
// validation never waits for the caches.
const MainCachesOnlyInput = "main-caches-only"

// MainCachesJob is the caller's job that calls the shared workflow with
// MainCachesOnlyInput set. It runs only on validate.yml's own push run on
// main, so a release calling validate.yml skips it.
const MainCachesJob = "main-caches"

// mainCacheSaveScopes is SaveMainCachesJob's token scopes beyond the
// GITHUB_TOKEN scopes. id-token: write is the OIDC token the job logs in to
// OpenBao with, so no other job holds it. It is no GITHUB_TOKEN scope, and it
// takes no read.
var mainCacheSaveScopes = []tokenScope{{"id-token", "write"}}

const (
	cacheRestoreBlock = "cache-restore"
	toolPlaceholder   = "{{tool}}"
	// registryGiven holds where the caller names a cache registry.
	registryGiven = "inputs." + CacheRegistryInput + " != ''"
	// hooksGiven holds where the caller names a hook for the hooks job.
	hooksGiven = "join(fromJSON(inputs.hooks), '') != ''"
	// onMain holds on a run of main, the one ref that writes the main scope.
	// OpenBao's role for the scope binds the same ref.
	onMain = "github.ref == 'refs/heads/main'"
	// mainCachesOnly holds where the caller asks for the main scope's caches
	// alone.
	mainCachesOnly = "inputs." + MainCachesOnlyInput
	// mainHeadStep opens the WarmMainCachesJob block, and reads whether main
	// has moved past the run's commit.
	mainHeadStep   = "Read whether main has moved past this commit"
	mainHeadOutput = "steps.main-head.outputs.current"
	// mainHeadCurrent holds in WarmMainCachesJob where main is still at the
	// run's commit, so its fill is the newest.
	mainHeadCurrent = mainHeadOutput + " == 'true'"
	// filledOutput is WarmMainCachesJob's output that mainHeadCurrent held,
	// so SaveMainCachesJob pushes only what a newest fill packed.
	filledOutput = "filled"
)

// cachedTool is one cache archive a job restores or saves, and the condition
// beside registryGiven under which it does. "" holds wherever the job runs.
type cachedTool struct {
	name, condition string
}

// goBuildFlags is GOFLAGS for every Go build in a job that reads the main
// scope's go-build archive, the shared workflow's jobs and the caller's alike.
// Go keys a build cache entry on the flags, so a job built with other flags
// finds none of the archive's entries.
const goBuildFlags = "-trimpath"

// stackCaches names each stack job's caches, the ones its tools read.
var stackCaches = map[string][]cachedTool{
	config.StackPython: {{"uv", ""}},
	config.StackGo:     {{"go-build", ""}, {"go-mod", ""}},
}

// hooksCaches are the hooks job's caches. pre-commit runs through uvx, so uv
// is one wherever the job runs. A Go hook such as gitleaks builds with Go's
// caches in a repo that declares no Go too, so those are the job's own there
// as well. golangci-lint keeps its own.
var hooksCaches = []cachedTool{
	{"pre-commit", ""},
	{"uv", ""},
	{"go-build", ""},
	{"go-mod", ""},
	{"golangci-lint", declares(config.StackGo)},
}

// mainCaches are the main scope's caches, each one that some job restores:
// a stack job's where its stack is declared, and the hooks job's where a hook
// is given. A cache that several jobs read is filled wherever any of them
// runs, so stackCaches and hooksCaches are the one record of who reads what.
func mainCaches() []cachedTool {
	var tools []cachedTool
	readers := map[string][]string{}
	read := func(tool cachedTool, where string) {
		if _, seen := readers[tool.name]; !seen {
			tools = append(tools, cachedTool{name: tool.name})
		}
		readers[tool.name] = append(readers[tool.name], joinConditions(where, tool.condition))
	}
	for _, stack := range slices.Sorted(maps.Keys(stackCaches)) {
		for _, tool := range stackCaches[stack] {
			read(tool, declares(stack))
		}
	}
	for _, tool := range hooksCaches {
		read(tool, hooksGiven)
	}
	for i, tool := range tools {
		tools[i].condition = anyOf(readers[tool.name]...)
	}
	return tools
}

// fillsMainCaches reports whether a call passing stacks and hooks leaves
// WarmMainCachesJob a cache to fill, by the conditions mainCaches writes: a
// stack whose job restores one, or a hook for the hooks job.
func fillsMainCaches(stacks, hooks []string) bool {
	return len(hooks) > 0 || slices.ContainsFunc(stacks, func(stack string) bool { return len(stackCaches[stack]) > 0 })
}

// CachesThroughRegistryVariable reports whether caller, a validate.yml that
// Generate rendered, restores and saves its cache archives through the
// registry CacheRegistryVariable names. It does where its MainCachesJob passes
// that variable as CacheRegistryInput, because Generate renders the job only
// where the call passes a job that restores a cache.
func CachesThroughRegistryVariable(caller string) (bool, error) {
	var callerFile struct {
		Jobs map[string]struct {
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(caller), &callerFile); err != nil {
		return false, fmt.Errorf("the caller does not parse: %w", err)
	}
	given, _ := callerFile.Jobs[MainCachesJob].With[CacheRegistryInput].(string)
	return given == interpolated("vars."+CacheRegistryVariable), nil
}

// anyOf is each condition joined by ||, each in parentheses where there are
// several.
func anyOf(conditions ...string) string {
	if len(conditions) == 1 {
		return conditions[0]
	}
	parts := make([]string, len(conditions))
	for i, condition := range conditions {
		parts[i] = "(" + condition + ")"
	}
	return strings.Join(parts, " || ")
}

// toolStep splits a block at the step naming toolPlaceholder, with the
// comment above it. before is every step ahead of it.
func toolStep(block, name string) (before, step string, err error) {
	before, step, ok := splitAtStep(block, func(line string) bool { return strings.Contains(line, toolPlaceholder) })
	if !ok {
		return "", "", fmt.Errorf("the %s block has no step naming %s", name, toolPlaceholder)
	}
	return before, step, nil
}

// stepsBefore is every step of a block ahead of the step named name, and the
// comment above that step stays with it.
func stepsBefore(block, name string) (string, error) {
	before, _, ok := splitAtStep(block, func(line string) bool { return line == "      - name: "+name })
	if !ok {
		return "", fmt.Errorf("no step is named %q", name)
	}
	return before, nil
}

// splitAtStep splits a block at the first step whose opening line opens
// matches, with the comment above that step. ok is false where none matches.
func splitAtStep(block string, opens func(line string) bool) (before, step string, ok bool) {
	lines := strings.Split(block, "\n")
	start := slices.IndexFunc(lines, func(line string) bool { return stepStartRE.MatchString(line) && opens(line) })
	if start < 0 {
		return "", "", false
	}
	for start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "#") {
		start--
	}
	return strings.TrimRight(strings.Join(lines[:start], "\n"), "\n"), strings.Join(lines[start:], "\n"), true
}

// eachTool is step once per tool, each run where registryGiven and the tool's
// condition hold, joined with also where it is not "". The comment above step
// is written once.
func eachTool(step string, tools []cachedTool, also string) (string, error) {
	var steps []string
	for i, tool := range tools {
		rendered := strings.ReplaceAll(step, toolPlaceholder, tool.name)
		if i > 0 {
			rendered = withoutLeadingComment(rendered)
		}
		condition := joinConditions(also, registryGiven, tool.condition)
		conditioned, err := withStepCondition(rendered, condition)
		if err != nil {
			return "", err
		}
		steps = append(steps, conditioned)
	}
	return joinSteps(steps...), nil
}

// joinConditions is each non-empty condition joined by &&, each in
// parentheses where there are several.
func joinConditions(conditions ...string) string {
	given := slices.DeleteFunc(slices.Clone(conditions), func(condition string) bool { return condition == "" })
	if len(given) == 1 {
		return given[0]
	}
	for i, condition := range given {
		given[i] = "(" + condition + ")"
	}
	return strings.Join(given, " && ")
}

// withoutLeadingComment drops the comment lines a step opens with.
func withoutLeadingComment(step string) string {
	lines := strings.Split(step, "\n")
	for len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[0]), "#") {
		lines = lines[1:]
	}
	return strings.Join(lines, "\n")
}

// cacheActionSteps is the cache-restore block's two steps: the checkout of
// the cache actions, run where the caller names a registry, and the restore
// that names toolPlaceholder.
func cacheActionSteps(blocksFS fs.FS) (checkout, restore string, err error) {
	block, err := loadBlock(blocksFS, cacheRestoreBlock)
	if err != nil {
		return "", "", err
	}
	if block == "" {
		return "", "", fmt.Errorf("no %s block for the jobs that restore a cache", cacheRestoreBlock)
	}
	checkout, restore, err = toolStep(stripDescription(block), cacheRestoreBlock)
	if err != nil {
		return "", "", err
	}
	checkout, err = withStepCondition(checkout, registryGiven)
	if err != nil {
		return "", "", fmt.Errorf("the %s block: %w", cacheRestoreBlock, err)
	}
	return checkout, restore, nil
}

// cacheRestoreSteps checks the cache actions out, then restores each tool's
// main-scope archive, each where the caller names a registry.
func cacheRestoreSteps(blocksFS fs.FS, tools []cachedTool) (string, error) {
	if len(tools) == 0 {
		return "", nil
	}
	checkout, restore, err := cacheActionSteps(blocksFS)
	if err != nil {
		return "", err
	}
	restores, err := eachTool(restore, tools, "")
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", cacheRestoreBlock, err)
	}
	return joinSteps(checkout, restores), nil
}

// cacheRestoreAction is the cache-restore action's path in SharedWorkflowsRepo.
const cacheRestoreAction = ".github/actions/cache-restore"

// callerCacheRestoreSteps restores each tool's main-scope archive in a job of
// a repository's validate.yml, where CacheRegistryVariable names a registry.
// The caller has no inputs and no checkout of the cache actions. So its
// restore calls the action from SharedWorkflowsRepo at ref, the release its
// validate job calls, and reads the registry from the variable. A remote
// composite action runs from its own copy of that repository, where restore.sh
// finds the helpers it sources beside it.
func callerCacheRestoreSteps(blocksFS fs.FS, tools []cachedTool, ref string) (string, error) {
	if len(tools) == 0 {
		return "", nil
	}
	_, restore, err := cacheActionSteps(blocksFS)
	if err != nil {
		return "", err
	}
	local := "uses: ./.reusable-workflows/" + cacheRestoreAction
	if !strings.Contains(restore, local) {
		return "", fmt.Errorf("the %s block's restore names no %s", cacheRestoreBlock, local)
	}
	restore = strings.Replace(restore, local, "uses: "+SharedWorkflowsRepo+"/"+cacheRestoreAction+"@"+ref, 1)
	restores, err := eachTool(restore, tools, "")
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", cacheRestoreBlock, err)
	}
	restores = strings.ReplaceAll(restores, "inputs."+CacheRegistryInput, "vars."+CacheRegistryVariable)
	for _, sharedOnly := range []string{"inputs.", "job.workflow_"} {
		if strings.Contains(restores, sharedOnly) {
			return "", fmt.Errorf("the %s block's restore reads %s, which only the shared workflow has", cacheRestoreBlock, sharedOnly)
		}
	}
	return restores, nil
}

// declaredIn resolves each tool's condition for a repository's validate.yml,
// which knows its declared stacks rather than reading them from an input. A
// tool restored where a stack is declared stays where categories holds that
// stack, with no condition, and goes where it does not.
func declaredIn(tools []cachedTool, categories []string) ([]cachedTool, error) {
	var resolved []cachedTool
	for _, tool := range tools {
		if tool.condition == "" {
			resolved = append(resolved, tool)
			continue
		}
		stack := slices.IndexFunc(config.Stacks, func(stack string) bool {
			return declares(precommit.StackToCategory(stack)) == tool.condition
		})
		if stack < 0 {
			return nil, fmt.Errorf("the %s cache is restored where %s, which a repository's validate.yml cannot read", tool.name, tool.condition)
		}
		if slices.Contains(categories, precommit.StackToCategory(config.Stacks[stack])) {
			resolved = append(resolved, cachedTool{name: tool.name})
		}
	}
	return resolved, nil
}

// mainCacheJobs is WarmMainCachesJob, then SaveMainCachesJob. Both run on
// main where the caller names a registry and sets MainCachesOnlyInput, which
// skips every validation job. A release's validation therefore never waits for
// them, and a tree that already passed still saves. continue-on-error holds for
// each whole job, so a failure in either fails no run. Neither starts a
// container, so each runs where the hooks job does. No cancel job follows
// them, because their failure says nothing about the commit.
//
// The warm job restores the archives first, does what the jobs that read them
// do, and packs each. It runs the repo's dependencies, its tests' init and
// every hook, so it holds contents: read alone. The save job checks out only
// the cache actions and runs none of the repo's code, so it alone holds
// id-token: write. A step is no fence around a credential its job can mint.
func mainCacheJobs(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout string) ([]string, error) {
	tools := mainCaches()
	warmBlock, err := mainCacheBlock(blocksFS, WarmMainCachesJob)
	if err != nil {
		return nil, err
	}
	head, warmSteps, _ := splitAtStep(stripDescription(warmBlock), func(line string) bool { return line != "      - name: "+mainHeadStep })
	if !strings.Contains(head, "      - name: "+mainHeadStep) {
		return nil, fmt.Errorf("the %s block opens on no step named %q", WarmMainCachesJob, mainHeadStep)
	}
	builds, pack, err := toolStep(warmSteps, WarmMainCachesJob)
	if err != nil {
		return nil, err
	}
	restores, err := cacheRestoreSteps(blocksFS, tools)
	if err != nil {
		return nil, err
	}
	goSetup, err := hookSetup(blocksFS, config.StackGo)
	if err != nil {
		return nil, err
	}
	packs, err := eachTool(pack, tools, "!"+canceledCheck)
	if err != nil {
		return nil, fmt.Errorf("the %s block: %w", WarmMainCachesJob, err)
	}
	saveBlock, err := mainCacheBlock(blocksFS, SaveMainCachesJob)
	if err != nil {
		return nil, err
	}
	_, push, err := toolStep(stripDescription(saveBlock), SaveMainCachesJob)
	if err != nil {
		return nil, err
	}
	actions, _, err := cacheActionSteps(blocksFS)
	if err != nil {
		return nil, err
	}
	pushes, err := eachTool(push, tools, "!"+canceledCheck)
	if err != nil {
		return nil, fmt.Errorf("the %s block: %w", SaveMainCachesJob, err)
	}
	lines := []string{
		"",
		fmt.Sprintf("  %s:", WarmMainCachesJob),
		fmt.Sprintf("    name: %q", blockTitle(warmBlock)),
		"    if: " + interpolated(mainCachesOnly+" && "+registryGiven+" && "+onMain),
		"    runs-on: " + interpolated(noContainerRunsOn),
		"    timeout-minutes: 60",
		"    continue-on-error: true",
		"    outputs:",
		"      " + filledOutput + ": " + interpolated(mainHeadOutput),
		"    permissions:",
	}
	lines = append(lines, permissionLines(workflowScopes, "      ", false)...)
	lines = append(lines,
		"    steps:",
		"",
		checkout,
		"",
		"      # generated:"+WarmMainCachesJob,
		indentComment(manifest.ApplyAll(joinSteps(head, withAddedStepCondition(joinSteps(restores, goSetup, builds, packs), mainHeadCurrent)))),
		"",
		fmt.Sprintf("  %s:", SaveMainCachesJob),
		fmt.Sprintf("    name: %q", blockTitle(saveBlock)),
		"    needs: "+WarmMainCachesJob,
		"    # It pushes whatever the warm job packed, however that job ended, where",
		"    # main was still at the run's commit when the warm job started.",
		"    if: "+interpolated("!"+canceledCheck+" && "+mainCachesOnly+" && "+registryGiven+" && "+onMain+" && needs."+WarmMainCachesJob+".outputs."+filledOutput+" == 'true'"),
		"    runs-on: "+interpolated(noContainerRunsOn),
		"    timeout-minutes: 30",
		"    continue-on-error: true",
		"    permissions:",
		"      # The pushes log in to OpenBao with the job's OIDC token, and each",
		"      # deletes the artifact it pushed.",
	)
	lines = append(lines, permissionLines(slices.Concat(gitHubTokenScopes, mainCacheSaveScopes), "      ", false)...)
	return append(lines,
		"    steps:",
		"",
		"      # generated:"+SaveMainCachesJob,
		indentComment(manifest.ApplyAll(joinSteps(actions, pushes))),
	), nil
}

// mainCacheBlock is the block named job, which no generation may lack.
func mainCacheBlock(blocksFS fs.FS, job string) (string, error) {
	block, err := loadBlock(blocksFS, job)
	if err != nil {
		return "", err
	}
	if block == "" {
		return "", fmt.Errorf("no %s block for the job that keeps the main scope's caches", job)
	}
	return block, nil
}
