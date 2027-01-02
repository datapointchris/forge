package precommit

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/toolchain"
)

// ConfigPath is the config this package generates, relative to the repo or
// directory it governs.
const ConfigPath = ".pre-commit-config.yaml"

// Both marker regexes tolerate leading whitespace because the same extractor
// serves .pre-commit-config.yaml, where markers sit at column zero, and
// validate.yml, where everything inside a job is indented six spaces. Anchored
// at ^ they match nothing in a workflow, which drops every section in one on
// the next sync.
var (
	markerRE    = regexp.MustCompile(`^\s*# > custom:(before|after):(\S+)`)
	generatedRE = regexp.MustCompile(`^\s*# generated:(\S+)`)
	hookIDRE    = regexp.MustCompile(`^\s+-\s*id:\s*(\S+)`)
	hookNameRE  = regexp.MustCompile(`^(\s+name:\s*)(.+)$`)
	repoLineRE  = regexp.MustCompile(`^\s*-\s*repo:\s*(\S+)`)
	topKeyRE    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*:`)
)

// JobHeader matches a workflow job key: two spaces, a name, a colon, nothing
// after it. Job keys are the only thing at that indent in a generated workflow.
//
// It is the second terminator a custom section needs, and only a workflow needs
// it. A pre-commit config puts a # generated: marker at the top of every block,
// so a section there ends at the next one. A workflow puts that marker *inside*
// the job, below the shared checkout, so a section reaching for it alone runs
// past the end of its own job and takes the next job's key and steps with it —
// which regeneration then emits a second time, duplicating the key.
//
// A pre-commit config has nothing at this shape to collide with: its repo
// entries open with a dash and every key below one is indented four or more.
var JobHeader = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)

// wholeScope is the one section key a job header does not terminate.
//
// after:all is appended below the last job rather than among a job's steps, so
// a job key there is the section's own content — a repo whose deploy suite is a
// hand-written job carries it exactly that way. Every other key names a block
// inside a job, where the next job key is the end.
const wholeScope = "after:all"

// categoryMap maps a block to the declared stack category that pulls it in.
//
// These categories are gated by something other than a component, and Generate
// seeds each one itself: sql by a declared dialect, compose-projects by a
// declared compose project, openapi by a declared OpenAPI document, git by the
// target being versioned, python-scripts
// by the scan finding a file identify cannot tag in a repo declaring Python,
// and go-release by a Go component whose releases go-semantic-release cuts.
//
// git is gated that way because its blocks hook commit-msg, which only fires on
// a commit. A target git does not version would carry hooks that can never run,
// and nothing would say so, because uninstalledHooks reports no missing stages
// where there is no .git to install them into.
//
// go-release needs both halves. The marker its hook refuses majors a release
// only under go-semantic-release's analyzer, and a major strands installs only
// for a Go module. Under python-semantic-release the hook's remedy cuts nothing.
var categoryMap = map[string]string{
	"conventional-commits":    "git",
	"ci-skip-marker":          "git",
	"python-format":           config.StackPython,
	"python-lint":             config.StackPython,
	"python-scripts":          ScriptCategory,
	"go":                      config.StackGo,
	"go-format-and-lint":      config.StackGo,
	"go-release-major":        goReleaseCategory,
	"vue":                     config.StackVue,
	"rust":                    config.StackRust,
	"swift":                   config.StackSwift,
	"lua":                     config.StackLua,
	"docker":                  config.StackDocker,
	"docker-compose-projects": composeCategory,
	"sql":                     "sql",
	"github-actions":          config.StackActions,
	"terraform":               config.StackTerraform,
	"terraform-lint-and-docs": config.StackTerraform,
	"kubernetes":              config.StackKubernetes,
	"mkdocs":                  config.StackMkDocs,
	"openapi-breaking":        openAPICategory,
}

// genericBlocks apply to every target regardless of stack. Membership is
// declared rather than inferred from categoryMap's gaps: rust and lua were
// absent from both for months, which read as generic, and every Go repo was
// being handed cargo-clippy and stylua hooks.
var genericBlocks = map[string]bool{
	"file-checks": true,
	"markdown":    true,
	"shell":       true,
	"codespell":   true,
	"refcheck":    true,
}

// knownAliases are hook IDs that standard blocks intentionally replace, listed
// so the safety check does not abort on a repo that still names the old id.
//
// Only 1:1 replacements belong here. A hook implying behavior no standard block
// provides — pytest, vitest, or a per-module go-vet-api — must keep triggering
// the abort, because aliasing it away silently drops that coverage. Those need a
// # > custom: marker instead.
var knownAliases = map[string]bool{
	// Superseded by ruff's rule sets.
	"flake8":       true,
	"bandit":       true,
	"pyupgrade":    true,
	"refurb":       true,
	"black":        true,
	"blacken-docs": true,
	"isort":        true,
	"ruff":         true,
	// Superseded by the uv-lock hook.
	"poetry-check":  true,
	"poetry-export": true,
	"poetry-lock":   true,
	// Same tool, different id, in the vue block.
	"eslint":           true,
	"prettier":         true,
	"stylelint":        true,
	"typecheck":        true,
	"typescript-check": true,
	// Same tool, different id, in the go-format-and-lint block.
	"gofmt":                  true,
	"go-fumpt-repo":          true,
	"golangci-lint-repo-mod": true,
	// Same tool, different id, in the terraform-lint-and-docs block.
	"terraform_tflint": true,
	"terraform_docs":   true,
	// Same tool, different id, in the lua block.
	"stylua-github": true,
	// jactionlint forks it, in the github-actions block.
	"actionlint": true,
	// Same tool, different id, in the docker block.
	"hadolint-docker": true,
	// Superseded by the fleet overlay's youtube-door hook, which git runs from its global config.
	"youtube-door": true,
}

// BlockName extracts the block name from a numbered filename.
// "05-file-checks.yml" -> "file-checks"
func BlockName(filename string) string {
	stem := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	idx := strings.Index(stem, "-")
	if idx >= 0 {
		return stem[idx+1:]
	}
	return stem
}

// BlockDescription returns the first comment line's text from a block.
func BlockDescription(content string) string {
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			return trimmed[2:]
		}
	}
	return ""
}

// ShouldIncludeBlock reports whether a block applies to the declared components.
// A block belonging to neither table is an error, not a default.
func ShouldIncludeBlock(blockName string, dirs map[string][]string) (bool, error) {
	if genericBlocks[blockName] {
		return true, nil
	}
	required, ok := categoryMap[blockName]
	if !ok {
		return false, fmt.Errorf("block %q is in neither categoryMap nor genericBlocks", blockName)
	}
	return len(dirs[required]) > 0, nil
}

// StackToCategory maps a declared stack to the block category that lints it.
// Most are identity; the registry names the technology, the block names the
// toolchain.
// A bespoke Astro blog keeps its own prettier and eslint setup in its
// package.json; it is deliberately not held to the shared frontend block, so it
// maps to a category no block claims and gets the generic hooks only.
func StackToCategory(stack string) string {
	switch stack {
	case config.StackNode:
		return config.StackVue
	default:
		return stack
	}
}

// dirsByCategory groups the declared component directories under the block
// category that lints them, preserving declaration order and dropping repeats.
func dirsByCategory(components []config.Component) map[string][]string {
	dirs := make(map[string][]string)
	for _, component := range components {
		category := StackToCategory(component.Stack)
		dir := component.Dir
		if dir == "" {
			dir = "."
		}
		if slices.Contains(dirs[category], dir) {
			continue
		}
		dirs[category] = append(dirs[category], dir)
	}
	return dirs
}

// declaredDirs is dirsByCategory plus the SQL block at the root where a dialect
// is declared. The SQL block is gated by the dialect rather than by a
// component: a repo's .sql files are not a build surface with a directory of
// their own, and no probe can tell postgres from sqlite by looking at them.
// The openapi block is gated by a declared document for the same reason, and
// takes the root because each document's path is relative to it.
//
// Generate seeds the rest, from compose_projects once it has checked them and
// from what it observes in the target.
func declaredDirs(declared *config.Toolchain) map[string][]string {
	dirs := dirsByCategory(declared.Components)
	if declared.SQLDialect != "" {
		dirs["sql"] = []string{"."}
	}
	if len(declared.OpenAPISpecs) > 0 {
		dirs[openAPICategory] = []string{"."}
	}
	return dirs
}

// DeclaredCategories is the block categories that the components, the SQL
// dialect and the OpenAPI documents of a declaration pull in, sorted. The
// precommit die deploys a tool config or a hook script only where its category
// is among them.
func DeclaredCategories(declared *config.Toolchain) []string {
	return slices.Sorted(maps.Keys(declaredDirs(declared)))
}

// renderForDirs resolves a block's directory placeholders, once per directory the
// stack was declared in. Identical renders collapse: the Go hooks walk every
// go.mod in the repo already, so api/ and cli/ produce one copy, not two.
//
// When a category genuinely renders more than once, hook ids and names take the
// directory as a suffix — pre-commit reports failures by hook, and two hooks
// called vue-eslint would leave no way to tell which app broke. A root
// component's hooks keep their ids, which withDirSuffixes accepts as standard.
//
// clis maps a terraform component's directory to the binary its hooks run in
// place of terraform, as terraformCLIs builds it.
func renderForDirs(b block, dirs []string, clis map[string]string) string {
	if len(dirs) == 0 {
		return b.Content
	}

	var renders, renderDirs []string
	for _, dir := range dirs {
		render := withTerraformCLI(applyDir(b.Content, dir), clis[dir])
		if !slices.Contains(renders, render) {
			renders = append(renders, render)
			renderDirs = append(renderDirs, dir)
		}
	}
	if len(renders) == 1 {
		return renders[0]
	}

	var suffixed []string
	for index, render := range renders {
		suffix := DirSuffix(renderDirs[index])
		if suffix == "" {
			suffixed = append(suffixed, render)
			continue
		}
		suffixed = append(suffixed, suffixHookNames(render, suffix))
	}
	return strings.Join(suffixed, "\n")
}

// DirSuffix is what a component's directory adds to a name derived from its
// stack: a hook id here, and a CI job id in ci.JobName. A root component adds
// nothing. Below the root it is "-" and the directory, with / and _ as -.
func DirSuffix(dir string) string {
	if dir == "" || dir == "." {
		return ""
	}
	return "-" + strings.NewReplacer("/", "-", "_", "-").Replace(dir)
}

// applyDir resolves {{dir}} for a `cd` target and {{dirprefix}} for a path
// anchor in a files: pattern. A root component needs "." for the first and an
// empty string for the second — "^\./" matches nothing pre-commit ever passes.
func applyDir(content, dir string) string {
	prefix := dir + "/"
	if dir == "." {
		prefix = ""
	}
	return strings.NewReplacer("{{dir}}", dir, "{{dirprefix}}", prefix).Replace(content)
}

// preCommitTerraform is the hook repo whose hooks read --hook-config=--tf-path.
const preCommitTerraform = "https://github.com/antonbabenko/pre-commit-terraform"

// terraformCLIs maps each terraform component's directory to the binary its
// hooks run, where that is not terraform. It refuses what
// config.TerraformCLIError refuses.
func terraformCLIs(components []config.Component) (map[string]string, error) {
	if err := config.TerraformCLIError(components); err != nil {
		return nil, err
	}
	clis := make(map[string]string)
	for _, component := range components {
		binary, err := component.TerraformBinary()
		if err != nil {
			return nil, err
		}
		if component.TerraformCLI == "" {
			continue
		}
		dir := component.Dir
		if dir == "" {
			dir = "."
		}
		clis[dir] = binary
	}
	return clis, nil
}

// withTerraformCLI points every pre-commit-terraform hook in content at cli.
// Left alone, those hooks run the terraform on PATH ahead of any tofu, and
// terraform refuses OpenTofu's encryption block. Hooks under any other repo
// entry, such as tflint, never call either binary and are left as they are.
func withTerraformCLI(content, cli string) string {
	if cli == "" {
		return content
	}
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	inPreCommitTerraform := false
	for _, line := range lines {
		out = append(out, line)
		if m := repoLineRE.FindStringSubmatch(line); m != nil {
			inPreCommitTerraform = m[1] == preCommitTerraform
			continue
		}
		if inPreCommitTerraform && hookIDRE.MatchString(line) {
			keys := strings.Repeat(" ", strings.Index(line, "id:"))
			out = append(out, keys+"args: [--hook-config=--tf-path="+cli+"]")
		}
	}
	return strings.Join(out, "\n")
}

func suffixHookNames(content, suffix string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if m := hookIDRE.FindStringSubmatch(line); m != nil {
			lines[i] = line + suffix
			continue
		}
		if m := hookNameRE.FindStringSubmatch(line); m != nil {
			lines[i] = m[1] + strings.TrimSpace(m[2]) + suffix
		}
	}
	return strings.Join(lines, "\n")
}

// ExtractCustomSections parses an existing config for custom marker sections.
// Returns a map keyed by "before:BLOCK" or "after:BLOCK".
//
// A section runs from its marker to the next marker, the next job key, a
// top-level key, or the end of the text. JobHeader says why the job key is
// there and wholeScope says which section it does not apply to. A top-level key
// below the last section belongs to the config rather than the section.
// RepoTopLevelKeys carries it, with every other key Generate does not write.
func ExtractCustomSections(configText string) map[string]string {
	sections := make(map[string]string)
	var currentKey string
	var currentLines []string

	closeSection := func() {
		if currentKey != "" {
			sections[currentKey] = joinTrimTrailing(currentLines)
		}
		currentKey = ""
		currentLines = nil
	}

	for _, line := range strings.Split(configText, "\n") {
		isCustom := markerRE.FindStringSubmatch(line)

		switch {
		case isCustom != nil:
			closeSection()
			currentKey = isCustom[1] + ":" + isCustom[2]
			currentLines = []string{line}
		case generatedRE.MatchString(line), topKeyRE.MatchString(line):
			closeSection()
		case currentKey != wholeScope && JobHeader.MatchString(line):
			closeSection()
		case currentKey != "":
			currentLines = append(currentLines, line)
		}
	}

	closeSection()
	return sections
}

// GetCustomHookIDs collects all hook IDs defined in custom sections.
func GetCustomHookIDs(customSections map[string]string) map[string]bool {
	ids := make(map[string]bool)
	for _, content := range customSections {
		for _, line := range strings.Split(content, "\n") {
			if m := hookIDRE.FindStringSubmatch(line); m != nil {
				ids[m[1]] = true
			}
		}
	}
	return ids
}

// StripHooksFromBlock removes hooks with the given IDs from a block's YAML
// content.
//
// A hook's extent is decided by indentation, not by what its lines look like.
// Treating any comment as the end of a hook left the body of a stripped hook
// behind as orphaned keys, which is invalid YAML — and a hook is exactly where
// a comment explaining a non-obvious entry belongs.
func StripHooksFromBlock(content string, hookIDs map[string]bool) string {
	if len(hookIDs) == 0 {
		return content
	}

	var result []string
	stripping := -1

	for _, line := range strings.Split(content, "\n") {
		if stripping >= 0 {
			if strings.TrimSpace(line) == "" || indentOf(line) > stripping {
				continue
			}
			stripping = -1
		}
		if m := hookIDRE.FindStringSubmatch(line); len(m) > 1 && hookIDs[m[1]] {
			stripping = indentOf(line)
			continue
		}
		result = append(result, line)
	}

	return strings.Join(result, "\n")
}

// containsHook reports whether any line declares a hook. hookIDRE anchors at
// the start of a line, so it only ever matches one line at a time.
func containsHook(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		if hookIDRE.MatchString(line) {
			return true
		}
	}
	return false
}

func indentOf(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// dropEmptyRepoEntries removes repo entries left with no hooks, which pre-commit
// rejects outright. Two things produce one: a custom section overriding the only
// hook a repo provides, and a marker placed mid-file — a section runs to the next
// marker or EOF, so it absorbs whatever sits below it, hooks included.
func dropEmptyRepoEntries(content string) string {
	var result []string
	var entry []string
	hasHook := false

	flush := func() {
		if hasHook {
			result = append(result, entry...)
		}
		entry = nil
		hasHook = false
	}

	for _, line := range strings.Split(content, "\n") {
		if repoLineRE.MatchString(line) {
			flush()
			entry = []string{line}
			continue
		}
		if entry == nil {
			result = append(result, line)
			continue
		}
		entry = append(entry, line)
		if hookIDRE.MatchString(line) {
			hasHook = true
		}
	}
	flush()

	return strings.Join(result, "\n")
}

// block holds a parsed block file.
type block struct {
	Name    string
	Content string
	Desc    string
}

// goReleaseCategory is the seeded category of the block refusing a commit
// message that would major a Go module.
const goReleaseCategory = "go-release"

// Versioning says whether git versions the target, which decides whether the
// commit-stage blocks are generated for it.
//
// A named type so a call site says which, where a bare true reads as nothing.
type Versioning bool

const (
	// Versioned targets get the commit-stage blocks.
	Versioned Versioning = true
	// Unversioned targets get none, since a commit-msg hook there never fires.
	Unversioned Versioning = false
)

// Observed is what the die read from the target itself, beside the registry's
// declaration: facts no declaration can carry without going stale.
type Observed struct {
	Versioning Versioning
	// Scripts are the tracked extensionless Python apps identify cannot tag.
	Scripts []string
	// GoSemanticRelease is whether a workflow invokes go-semantic-release.
	GoSemanticRelease bool
	// RepoTopLevelKeys is the config's own top-level keys, from
	// RepoTopLevelKeys, written back as they stand.
	RepoTopLevelKeys string
}

// Generate composes a .pre-commit-config.yaml from blocks and custom sections.
// Every rev comes from the manifest, and a block's pin it cannot fill is an
// error rather than a config pre-commit would reject at install.
//
// Components carry where each stack lives, so a stack block is rendered once per
// directory it was declared in. A repo whose frontend is in web/ and one whose
// frontend is in frontend/ get hooks that enter the right directory — the block
// itself names neither.
func Generate(
	blocksFS fs.FS,
	manifest *toolchain.Toolchain,
	declared *config.Toolchain,
	customSections map[string]string,
	observed Observed,
) (string, error) {
	dirs := declaredDirs(declared)
	clis, err := terraformCLIs(declared.Components)
	if err != nil {
		return "", err
	}
	composeArgs, composeFiles, err := composeProjects(declared)
	if err != nil {
		return "", err
	}
	if composeArgs != "" {
		dirs[composeCategory] = []string{"."}
	}
	openAPIArgs, err := openAPISpecs(declared)
	if err != nil {
		return "", err
	}
	// The commit-stage blocks are gated by git being present, for the reason in
	// categoryMap. Seeded exactly as sql is: neither has a build directory of
	// its own, so both take the root.
	if observed.Versioning == Versioned {
		dirs["git"] = []string{"."}
		if _, goDeclared := dirs[config.StackGo]; goDeclared && observed.GoSemanticRelease {
			dirs[goReleaseCategory] = []string{"."}
		}
	}
	// Seeded from the scan for the same reason: an app identify cannot tag is
	// not a build surface with a directory of its own, and no declaration can
	// name it without going stale the next time one is added. The scan decides
	// which files, and a declared Python component decides whether, for the
	// reason PythonDeclared gives.
	scriptsPattern := ScriptsPattern(observed.Scripts)
	if scriptsPattern != "" && PythonDeclared(declared) {
		dirs[ScriptCategory] = []string{"."}
	}
	blocks, err := loadBlocks(blocksFS, dirs)
	if err != nil {
		return "", err
	}

	customIDs := GetCustomHookIDs(customSections)

	var lines []string
	lines = append(lines, manifest.Stamp())
	lines = append(lines, "fail_fast: true")
	lines = append(lines, "default_stages: [pre-commit]")
	if declared.Exclude != "" {
		lines = append(lines, fmt.Sprintf("exclude: %s", declared.Exclude))
	}
	if observed.RepoTopLevelKeys != "" {
		lines = append(lines, observed.RepoTopLevelKeys)
	}
	lines = append(lines, "repos:")

	for _, b := range blocks {
		rendered := strings.NewReplacer(
			"{{dialect}}", declared.SQLDialect,
			"{{scripts}}", scriptsPattern,
			"{{compose_projects}}", composeArgs,
			"{{compose_project_files}}", composeFiles,
			"{{openapi_breaking_script}}", OpenAPIBreakingScript,
			"{{go_test_affected_packages_script}}", GoTestAffectedPackagesScript,
			"{{openapi_specs}}", openAPIArgs,
			"{{codespell_args}}", codespellArgs(declared),
		).Replace(renderForDirs(b, dirs[categoryMap[b.Name]], clis))
		content := manifest.ApplyPreCommitPins(StripHooksFromBlock(rendered, customIDs))
		content = dropEmptyRepoEntries(content)
		desc := BlockDescription(content)

		// Insert custom hooks that go BEFORE this block
		if section, ok := customSections["before:"+b.Name]; ok {
			lines = append(lines, "")
			lines = append(lines, manifest.ApplyPreCommitPins(section))
		}

		// Strip leading description comment (it's moved to the generated: header)
		stripped := content
		if desc != "" {
			contentLines := strings.Split(content, "\n")
			if len(contentLines) > 0 && strings.TrimSpace(contentLines[0]) == "# "+desc {
				stripped = strings.Join(contentLines[1:], "\n")
			}
		}

		// A block every one of whose hooks the repo overrides contributes nothing
		// but its header, which reads as if generation dropped the hooks.
		if containsHook(stripped) {
			lines = append(lines, "")
			lines = append(lines, fmt.Sprintf("# generated:%s - %s", b.Name, desc))
			lines = append(lines, stripped)
		}

		// Insert custom hooks that go AFTER this block
		if section, ok := customSections["after:"+b.Name]; ok {
			lines = append(lines, "")
			lines = append(lines, manifest.ApplyPreCommitPins(section))
		}
	}

	// Custom hooks after everything. Every section is the repo's own apart from
	// the revs of repos the manifest declares and the versions of modules it
	// pins, which a bump would otherwise leave behind in it.
	if section, ok := customSections["after:all"]; ok {
		lines = append(lines, "")
		lines = append(lines, manifest.ApplyPreCommitPins(section))
	}

	lines = append(lines, "")
	config := strings.Join(lines, "\n")
	if missing := toolchain.Unpinned(config); len(missing) > 0 {
		return "", fmt.Errorf("the versions file pins nothing for these:%s", toolchain.UnpinnedList(missing))
	}
	if fresh := toolchain.FreshResolves(config); len(fresh) > 0 {
		return "", fmt.Errorf("fetched at no release, so every run takes the newest: %s", strings.Join(fresh, ", "))
	}
	return config, nil
}

// composeCategory gates the docker-compose-projects block. A declared project
// seeds it, as a dialect seeds sql.
const composeCategory = "compose-projects"

// composeProjects renders the declared compose projects as the
// docker-compose-projects hook's args, one string of flags per project, and as
// the files pattern matching every file they read.
//
// A project needs an env file, because without one the docker block's per-file
// parse already checks its files. It needs a docker component, because CI
// installs docker compose only where one is declared. The hook splits each
// project's flags on whitespace, so a path holding any is refused here.
func composeProjects(declared *config.Toolchain) (args, files string, err error) {
	if len(declared.ComposeProjects) == 0 {
		return "", "", nil
	}
	if !slices.ContainsFunc(declared.Components, func(c config.Component) bool { return c.Stack == config.StackDocker }) {
		return "", "", errors.New("compose_projects needs a docker component, whose CI setup installs docker compose")
	}
	var projects, paths []string
	for i, project := range declared.ComposeProjects {
		if len(project.Files) == 0 || project.EnvFile == "" {
			return "", "", fmt.Errorf("compose project %d needs files and an env_file: without an env file, the docker block's per-file parse already checks it", i+1)
		}
		flags := []string{"--env-file", project.EnvFile}
		for _, file := range project.Files {
			flags = append(flags, "-f", file)
		}
		for _, path := range append([]string{project.EnvFile}, project.Files...) {
			if strings.ContainsAny(path, " \t") {
				return "", "", fmt.Errorf("compose project %d names %q, and the hook splits a project's flags on whitespace", i+1, path)
			}
			if quoted := regexp.QuoteMeta(path); !slices.Contains(paths, quoted) {
				paths = append(paths, quoted)
			}
		}
		projects = append(projects, strconv.Quote(strings.Join(flags, " ")))
	}
	return "[" + strings.Join(projects, ", ") + "]", "^(" + strings.Join(paths, "|") + ")$", nil
}

// openAPICategory gates the openapi-breaking block. A declared OpenAPI document
// seeds it, as a dialect seeds sql.
const openAPICategory = "openapi"

// OpenAPIBreakingScript is where the precommit die writes the script the
// openapi-breaking hook runs, relative to the repo's root.
const OpenAPIBreakingScript = "tools/openapi-breaking"

// GoTestAffectedPackagesScript is where the precommit die writes the script the
// go-test-repo-mod hook runs, relative to the repo's root.
const GoTestAffectedPackagesScript = "tools/go-test-affected-packages"

// openAPISpecs renders the declared OpenAPI documents as the openapi-breaking
// hook's args: a --spec for each, with its --release-tags and
// --compare-pushes-with-release after it.
//
// Two entries naming one path would compare it twice, perhaps against two tag
// families, so a repeat is refused rather than collapsed. A push compared with
// a release needs a glob to find one, so the flag without release_tags is
// refused too.
func openAPISpecs(declared *config.Toolchain) (string, error) {
	if len(declared.OpenAPISpecs) == 0 {
		return "", nil
	}
	var words, paths []string
	for i, spec := range declared.OpenAPISpecs {
		if spec.Path == "" {
			return "", fmt.Errorf("openapi_specs entry %d names no path", i+1)
		}
		if slices.Contains(paths, spec.Path) {
			return "", fmt.Errorf("openapi_specs names %s twice", spec.Path)
		}
		if spec.ComparePushesWithRelease && spec.ReleaseTags == "" {
			return "", fmt.Errorf("openapi_specs entry for %s sets compare_pushes_with_release and names no release_tags", spec.Path)
		}
		paths = append(paths, spec.Path)
		words = append(words, strconv.Quote("--spec"), strconv.Quote(spec.Path))
		if spec.ReleaseTags != "" {
			words = append(words, strconv.Quote("--release-tags"), strconv.Quote(spec.ReleaseTags))
		}
		if spec.ComparePushesWithRelease {
			words = append(words, strconv.Quote("--compare-pushes-with-release"))
		}
	}
	return "[" + strings.Join(words, ", ") + "]", nil
}

// codespellBaseArgs are the codespell hook's args in every repo. The codespell
// block's comments say why each one is there.
var codespellBaseArgs = []string{"-H", "--builtin", "clear,rare", "--uri-ignore-words-list=*"}

// keywordsCodespellCorrects names, for a stack, each keyword of its language
// that codespell's dictionaries correct. Swift's `inout` reads as a typo of
// `input`, so every Swift file that passes a parameter by reference would fail
// the hook.
var keywordsCodespellCorrects = map[string][]string{
	config.StackSwift: {"inout"},
}

// codespellArgs renders the codespell hook's args, ignoring the keywords of
// each declared stack. Given on the command line, `--ignore-words-list` adds to
// the list a repo keeps in `.codespellrc` or `pyproject.toml`, as codespell
// 2.4.1 read both on 2026-12-28, so no repo loses a word of its own. Each arg
// is single-quoted, so a repo declaring no such stack keeps its line as it is.
func codespellArgs(declared *config.Toolchain) string {
	var words []string
	for _, component := range declared.Components {
		for _, word := range keywordsCodespellCorrects[component.Stack] {
			if !slices.Contains(words, word) {
				words = append(words, word)
			}
		}
	}
	args := slices.Clone(codespellBaseArgs)
	if len(words) > 0 {
		args = append(args, "--ignore-words-list="+strings.Join(words, ","))
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = "'" + arg + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// GetExistingHookIDs extracts all hook IDs from an existing config.
func GetExistingHookIDs(configText string) map[string]bool {
	ids := make(map[string]bool)
	for _, line := range strings.Split(configText, "\n") {
		if m := hookIDRE.FindStringSubmatch(line); m != nil {
			ids[m[1]] = true
		}
	}
	return ids
}

// GetStandardHookIDs extracts all hook IDs from standard block files.
func GetStandardHookIDs(blocksFS fs.FS) (map[string]bool, error) {
	ids := make(map[string]bool)

	err := fs.WalkDir(blocksFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			return nil
		}
		data, err := fs.ReadFile(blocksFS, path)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if m := hookIDRE.FindStringSubmatch(line); m != nil {
				ids[m[1]] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	for alias := range knownAliases {
		ids[alias] = true
	}
	return ids, nil
}

// SafetyCheck returns unknown hook IDs that exist in the current config but aren't
// in standard blocks and have no custom markers. Non-empty result means abort.
//
// Marking one hook must not disarm the check for the rest of the file: a repo is
// marked up incrementally, and the first marker added is exactly when an unmarked
// sibling is most likely to be sitting one block away.
func SafetyCheck(configText string, blocksFS fs.FS, declared *config.Toolchain, customSections map[string]string) ([]string, error) {
	existing := GetExistingHookIDs(configText)
	marked := GetCustomHookIDs(customSections)
	standard, err := GetStandardHookIDs(blocksFS)
	if err != nil {
		return nil, err
	}
	standard = withDirSuffixes(standard, declared)

	var unknown []string
	for id := range existing {
		if !standard[id] && !marked[id] {
			unknown = append(unknown, id)
		}
	}
	sort.Strings(unknown)
	return unknown, nil
}

// withDirSuffixes adds the per-directory ids renderForDirs produces when one
// category's renders differ, which the block files themselves never contain.
//
// Without this a repo is rejected by its own generated config: timeline holds
// three npm packages, so its vue hooks are written as vue-eslint-client,
// -server and -shared, and the second sync aborted on all nine as unrecognized.
// It stayed a version behind the fleet because of it. Only suffixes built from
// a declared directory are accepted, so a genuinely unknown hook that merely
// starts with a standard id is still reported.
func withDirSuffixes(standard map[string]bool, declared *config.Toolchain) map[string]bool {
	if declared == nil {
		return standard
	}

	widened := make(map[string]bool, len(standard))
	for id := range standard {
		widened[id] = true
	}
	for _, component := range declared.Components {
		suffix := DirSuffix(component.Dir)
		if suffix == "" {
			continue
		}
		for id := range standard {
			widened[id+suffix] = true
		}
	}
	return widened
}

// Check reports the hook IDs that would abort a real Run: present in the
// existing config, not provided by a standard block, and not under a custom
// marker. Empty means a sync would land cleanly.
func Check(blocksFS fs.FS, declared *config.Toolchain) ([]string, error) {
	data, err := os.ReadFile(".pre-commit-config.yaml")
	if err != nil {
		return nil, nil // no config yet; nothing to preserve
	}
	configText := string(data)
	return SafetyCheck(configText, blocksFS, declared, ExtractCustomSections(configText))
}

// loadBlocks reads and filters block files from the filesystem.
func loadBlocks(blocksFS fs.FS, dirs map[string][]string) ([]block, error) {
	var names []string
	err := fs.WalkDir(blocksFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if len(name) > 0 && name[0] >= '0' && name[0] <= '9' {
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scanning blocks: %w", err)
	}

	sort.Strings(names)

	var blocks []block
	for _, name := range names {
		blockName := BlockName(name)
		include, err := ShouldIncludeBlock(blockName, dirs)
		if err != nil {
			return nil, err
		}
		if !include {
			continue
		}
		data, err := fs.ReadFile(blocksFS, name)
		if err != nil {
			return nil, fmt.Errorf("reading block %s: %w", name, err)
		}
		blocks = append(blocks, block{
			Name:    blockName,
			Content: strings.TrimRight(string(data), "\n"),
			Desc:    BlockDescription(string(data)),
		})
	}

	return blocks, nil
}

func joinTrimTrailing(lines []string) string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// ShellcheckDisables renders a repo's declared exceptions as the block appended
// to its deployed .shellcheckrc.
//
// Printed as an appendix rather than merged into the shared config, so one
// writer owns that file and a repo declaring nothing still gets the shared
// config byte for byte. Each exception carries its reason so it can be
// re-examined instead of inherited.
func ShellcheckDisables(declared *config.Toolchain) string {
	if declared == nil || len(declared.ShellcheckDisable) == 0 {
		return ""
	}

	var out strings.Builder
	out.WriteString("\n# Repo-specific exceptions, declared in the registry rather than written\n")
	out.WriteString("# here — see toolchain.shellcheck_disable. Each one carries its reason so\n")
	out.WriteString("# it can be re-examined instead of inherited.\n")
	for _, exception := range declared.ShellcheckDisable {
		out.WriteString("\n")
		for _, line := range strings.Split(exception.Reason, "\n") {
			fmt.Fprintf(&out, "# %s\n", line)
		}
		fmt.Fprintf(&out, "disable=%s\n", exception.Rule)
	}
	return out.String()
}
