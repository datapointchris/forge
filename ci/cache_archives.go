package ci

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/toolchain"
)

// CacheRegistryInput is the shared workflow's input naming the registry that
// holds the repo's CI cache archives. Empty restores and saves nothing, as on
// a hosted runner, which reaches no private registry.
const CacheRegistryInput = "cache-registry"

// CacheRegistryVariable is the repository variable naming the homelab's
// registry, which a private repo's caller passes as CacheRegistryInput. The
// address then stays out of every committed file.
const CacheRegistryVariable = "HOMELAB_REGISTRY"

// SaveMainCachesJob is the shared workflow's job that writes the main scope's
// archives, on main.
const SaveMainCachesJob = "save-main-caches"

// mainCacheSaveScopes is SaveMainCachesJob's token scopes beyond contents:
// read. id-token: write is the OIDC token the job logs in to OpenBao with, so
// no other job holds it. It is no GITHUB_TOKEN scope, and it takes no read.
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
)

// cachedTool is one cache archive a job restores or saves, and the condition
// beside registryGiven under which it does. "" holds wherever the job runs.
type cachedTool struct {
	name, condition string
}

// stackCaches names each stack job's caches, the ones its tools read.
var stackCaches = map[string][]cachedTool{
	config.StackPython: {{"uv", ""}},
	config.StackGo:     {{"go-build", ""}, {"go-mod", ""}},
}

// hooksCaches are the hooks job's caches. pre-commit runs through uvx, so uv
// is one wherever the job runs. The Go hooks build with Go's caches, and
// golangci-lint keeps its own.
var hooksCaches = []cachedTool{
	{"pre-commit", ""},
	{"uv", ""},
	{"go-build", declares(config.StackGo)},
	{"go-mod", declares(config.StackGo)},
	{"golangci-lint", declares(config.StackGo)},
}

// mainCaches are SaveMainCachesJob's caches: each one a job restores, under
// the condition where some job reads it.
var mainCaches = []cachedTool{
	{"go-build", declares(config.StackGo)},
	{"go-mod", declares(config.StackGo)},
	{"golangci-lint", declares(config.StackGo) + " && " + hooksGiven},
	{"uv", declares(config.StackPython) + " || " + hooksGiven},
	{"pre-commit", hooksGiven},
}

// toolStep splits a block at the step naming toolPlaceholder, with the
// comment above it. before is every step ahead of it.
func toolStep(block, name string) (before, step string, err error) {
	lines := strings.Split(block, "\n")
	start := slices.IndexFunc(lines, func(line string) bool {
		return stepStartRE.MatchString(line) && strings.Contains(line, toolPlaceholder)
	})
	if start < 0 {
		return "", "", fmt.Errorf("the %s block has no step naming %s", name, toolPlaceholder)
	}
	for start > 0 && strings.HasPrefix(strings.TrimSpace(lines[start-1]), "#") {
		start--
	}
	return strings.TrimRight(strings.Join(lines[:start], "\n"), "\n"), strings.Join(lines[start:], "\n"), nil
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

// cacheRestoreSteps checks the cache actions out, then restores each tool's
// main-scope archive, each where the caller names a registry.
func cacheRestoreSteps(blocksFS fs.FS, tools []cachedTool) (string, error) {
	if len(tools) == 0 {
		return "", nil
	}
	block, err := loadBlock(blocksFS, cacheRestoreBlock)
	if err != nil {
		return "", err
	}
	if block == "" {
		return "", fmt.Errorf("no %s block for the jobs that restore a cache", cacheRestoreBlock)
	}
	checkout, restore, err := toolStep(stripDescription(block), cacheRestoreBlock)
	if err != nil {
		return "", err
	}
	checkout, err = withStepCondition(checkout, registryGiven)
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", cacheRestoreBlock, err)
	}
	restores, err := eachTool(restore, tools, "")
	if err != nil {
		return "", fmt.Errorf("the %s block: %w", cacheRestoreBlock, err)
	}
	return joinSteps(checkout, restores), nil
}

// saveMainCachesJob writes the main scope's archives on a push to main. It
// needs no other job, so a tree that already passed, whose every other job
// skips, still saves. It restores the archives first, does what the jobs that
// read them do, and saves each. A failure in it fails neither the run nor a
// release behind it, because continue-on-error holds for the whole job. It
// starts no container, so it runs where the hooks job does. No cancel job
// follows it, because its failure says nothing about the commit.
func saveMainCachesJob(blocksFS fs.FS, manifest *toolchain.Toolchain, checkout string) ([]string, error) {
	block, err := loadBlock(blocksFS, SaveMainCachesJob)
	if err != nil {
		return nil, err
	}
	if block == "" {
		return nil, fmt.Errorf("no %s block for the job that saves the main scope's caches", SaveMainCachesJob)
	}
	builds, save, err := toolStep(stripDescription(block), SaveMainCachesJob)
	if err != nil {
		return nil, err
	}
	restores, err := cacheRestoreSteps(blocksFS, mainCaches)
	if err != nil {
		return nil, err
	}
	goSetup, err := hookSetup(blocksFS, config.StackGo)
	if err != nil {
		return nil, err
	}
	saves, err := eachTool(save, mainCaches, "!"+canceledCheck)
	if err != nil {
		return nil, fmt.Errorf("the %s block: %w", SaveMainCachesJob, err)
	}
	lines := []string{
		"",
		fmt.Sprintf("  %s:", SaveMainCachesJob),
		fmt.Sprintf("    name: %q", blockTitle(block)),
		"    if: " + interpolated(registryGiven+" && "+onMain),
		"    runs-on: " + interpolated(noContainerRunsOn),
		"    timeout-minutes: 60",
		"    continue-on-error: true",
		"    permissions:",
		"      # The saves log in to OpenBao with the job's OIDC token.",
	}
	lines = append(lines, permissionLines(slices.Concat(workflowScopes, mainCacheSaveScopes), "      ", false)...)
	return append(lines,
		"    steps:",
		"",
		checkout,
		"",
		"      # generated:"+SaveMainCachesJob,
		indentComment(manifest.ApplyAll(joinSteps(restores, goSetup, builds, saves))),
	), nil
}
