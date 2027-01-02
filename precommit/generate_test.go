package precommit

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/toolchain"
)

func makeTestBlocks() fstest.MapFS {
	return fstest.MapFS{
		"00-conventional-commits.yml": &fstest.MapFile{
			Data: []byte("  # Conventional commits\n" +
				"  - repo: https://example.com/commits\n" +
				"    hooks:\n" +
				"      - id: conventional-pre-commit\n"),
		},
		"05-file-checks.yml": &fstest.MapFile{
			Data: []byte("  # File format checks\n" +
				"  - repo: https://example.com/hooks\n" +
				"    hooks:\n" +
				"      - id: check-yaml\n" +
				"      - id: check-toml\n"),
		},
		"30-python-format.yml": &fstest.MapFile{
			Data: []byte("  # Python: formatting\n" +
				"  - repo: https://example.com/ruff\n" +
				"    hooks:\n" +
				"      - id: ruff-format\n"),
		},
		"40-go.yml": &fstest.MapFile{
			Data: []byte("  # Go\n" +
				"  - repo: https://example.com/go\n" +
				"    hooks:\n" +
				"      - id: go-vet\n"),
		},
	}
}

func detected(techs ...string) *config.Toolchain {
	declared := &config.Toolchain{}
	for _, tech := range techs {
		declared.Components = append(declared.Components, config.Component{Stack: tech, Dir: "."})
	}
	return declared
}

// at builds a toolchain from stack/dir pairs.
func at(pairs ...string) *config.Toolchain {
	declared := &config.Toolchain{}
	for i := 0; i < len(pairs); i += 2 {
		declared.Components = append(declared.Components, config.Component{Stack: pairs[i], Dir: pairs[i+1]})
	}
	return declared
}

func getHookIDs(config string) []string {
	re := regexp.MustCompile(`(?m)^\s+-\s*id:\s*(\S+)`)
	matches := re.FindAllStringSubmatch(config, -1)
	var ids []string
	for _, m := range matches {
		ids = append(ids, m[1])
	}
	return ids
}

func getGeneratedBlocks(config string) []string {
	re := regexp.MustCompile(`(?m)^# generated:(\S+)`)
	matches := re.FindAllStringSubmatch(config, -1)
	var names []string
	for _, m := range matches {
		names = append(names, m[1])
	}
	return names
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func indexOf(slice []string, item string) int {
	for i, s := range slice {
		if s == item {
			return i
		}
	}
	return -1
}

func TestBlockName(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"05-file-checks.yml", "file-checks"},
		{"30-python-format.yml", "python-format"},
		{"00-conventional-commits.yml", "conventional-commits"},
	}
	for _, tc := range tests {
		got := BlockName(tc.input)
		if got != tc.want {
			t.Errorf("BlockName(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestShouldIncludeBlock(t *testing.T) {
	dirs := dirsByCategory(detected("python", "actions").Components)

	mustInclude := func(name string, want bool) {
		t.Helper()
		got, err := ShouldIncludeBlock(name, dirs)
		if err != nil {
			t.Fatalf("ShouldIncludeBlock(%q): %v", name, err)
		}
		if got != want {
			t.Errorf("ShouldIncludeBlock(%q) = %v, want %v", name, got, want)
		}
	}

	mustInclude("file-checks", true)
	mustInclude("python-format", true)
	mustInclude("go", false)
	mustInclude("vue", false)

	// The commit-stage block is gated on git the way sql is gated on a
	// dialect: by a category Generate seeds, not by a declared component.
	mustInclude("conventional-commits", false)

	dirs["git"] = []string{"."}
	mustInclude("conventional-commits", true)
}

// A block in neither table reading as generic silently ships cargo and stylua
// hooks to every Go and Python repo.
func TestShouldIncludeBlockRejectsUnclassified(t *testing.T) {
	if _, err := ShouldIncludeBlock("brand-new-stack", nil); err == nil {
		t.Error("an unclassified block should be an error, not a default")
	}
}

// Every real block must be classified, so adding one cannot repeat the leak.
func TestEveryRealBlockIsClassified(t *testing.T) {
	entries, err := os.ReadDir("../pre-commit/blocks")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := BlockName(entry.Name())
		if _, err := ShouldIncludeBlock(name, nil); err != nil {
			t.Errorf("block %s: %v", name, err)
		}
	}
}

func TestGenerateSimpleConfig(t *testing.T) {
	blocks := makeTestBlocks()
	config, err := Generate(blocks, testToolchain(t), detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(config, "# generated:conventional-commits") {
		t.Error("missing conventional-commits block")
	}
	if !strings.Contains(config, "# generated:file-checks") {
		t.Error("missing file-checks block")
	}
	if !strings.Contains(config, "# generated:python-format") {
		t.Error("missing python-format block")
	}
	if strings.Contains(config, "go-vet") {
		t.Error("go-vet should not be present")
	}
	if strings.Contains(config, "custom") {
		t.Error("no custom sections expected")
	}
}

func TestCustomSectionsPreserved(t *testing.T) {
	blocks := makeTestBlocks()
	custom := map[string]string{
		"before:file-checks": "# > custom:before:file-checks - Stats capture\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: devstats-capture",
		"after:python-format": "# > custom:after:python-format - Custom linter\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: my-linter",
		"after:all": "# > custom:after:all - Tests\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: pytest-results",
	}

	config, err := Generate(blocks, testToolchain(t), detected("python"), custom, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	hooks := getHookIDs(config)
	captureIdx := indexOf(hooks, "devstats-capture")
	fileChecksIdx := indexOf(hooks, "check-yaml")
	linterIdx := indexOf(hooks, "my-linter")
	pytestIdx := indexOf(hooks, "pytest-results")

	if captureIdx < 0 {
		t.Fatal("devstats-capture not found")
	}
	if captureIdx >= fileChecksIdx {
		t.Error("custom:before:file-checks should come before file-checks")
	}
	if linterIdx < indexOf(hooks, "ruff-format") {
		t.Error("custom:after:python-format should come after python-format")
	}
	if pytestIdx != len(hooks)-1 {
		t.Error("custom:after:all should be last")
	}
}

func TestExtractCustomSections(t *testing.T) {
	configText := "repos:\n" +
		"# > custom:before:file-checks - Stats capture\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: devstats-capture\n" +
		"\n" +
		"# generated:file-checks - File checks\n" +
		"  - repo: https://example.com\n" +
		"\n" +
		"# > custom:after:all - Tests\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: pytest-results\n"

	sections := ExtractCustomSections(configText)

	if _, ok := sections["before:file-checks"]; !ok {
		t.Error("missing before:file-checks section")
	}
	if _, ok := sections["after:all"]; !ok {
		t.Error("missing after:all section")
	}
	if !strings.Contains(sections["before:file-checks"], "devstats-capture") {
		t.Error("before:file-checks should contain devstats-capture")
	}
	if !strings.Contains(sections["after:all"], "pytest-results") {
		t.Error("after:all should contain pytest-results")
	}
}

// A workflow indents every marker inside a job, so extraction that anchored at
// ^ found nothing there: before:/after: sections were silently dropped on the
// next sync, and an unterminated after:<block> absorbed the jobs after it.
func TestExtractCustomSectionsIndented(t *testing.T) {
	workflow := "jobs:\n" +
		"  rust:\n" +
		"    steps:\n" +
		"      # > custom:before:rust - System headers\n" +
		"      - run: apt-get install -y libwebkit2gtk-4.1-dev\n" +
		"\n" +
		"      # generated:rust\n" +
		"      - run: cargo test\n"

	sections := ExtractCustomSections(workflow)

	if _, ok := sections["before:rust"]; !ok {
		t.Fatal("missing before:rust section")
	}
	if !strings.Contains(sections["before:rust"], "libwebkit2gtk") {
		t.Error("before:rust should contain the apt-get step")
	}
	if strings.Contains(sections["before:rust"], "cargo test") {
		t.Error("indented # generated: must terminate the section")
	}
}

// The last section in a job has no marker below it, so the job key is the only
// thing that can end it. Without that terminator it runs to the next marker,
// which is inside the *following* job, below that job's checkout.
func TestAJobKeyTerminatesASection(t *testing.T) {
	workflow := "jobs:\n" +
		"  python:\n" +
		"    steps:\n" +
		"      # generated:python\n" +
		"      - run: pytest\n" +
		"\n" +
		"      # > custom:after:python - extra\n" +
		"      - run: echo extra\n" +
		"\n" +
		"  terraform:\n" +
		"    steps:\n" +
		"      - uses: actions/checkout@v7\n"

	section := ExtractCustomSections(workflow)["after:python"]

	if !strings.Contains(section, "echo extra") {
		t.Fatalf("after:python lost its own step: %q", section)
	}
	if strings.Contains(section, "terraform:") || strings.Contains(section, "checkout") {
		t.Errorf("after:python ran into the next job:\n%s", section)
	}
}

// The terminator is inert in a .pre-commit-config.yaml, which is what lets one
// extractor serve both grammars. Nothing in one is at a job key's shape: repo
// entries open with a dash and every key below one is indented four or more.
func TestAPreCommitSectionIsNotCutByTheJobTerminator(t *testing.T) {
	configText := "repos:\n" +
		"# > custom:after:all - Tests\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: pytest-results\n" +
		"        name: pytest\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: bats\n"

	section := ExtractCustomSections(configText)["after:all"]

	for _, want := range []string{"pytest-results", "bats"} {
		if !strings.Contains(section, want) {
			t.Errorf("after:all lost %s:\n%s", want, section)
		}
	}
}

func TestRoundtripPreservesCustom(t *testing.T) {
	blocks := makeTestBlocks()
	custom := map[string]string{
		"before:file-checks": "# > custom:before:file-checks - Capture\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: devstats-capture",
	}

	config1, err := Generate(blocks, testToolchain(t), detected("python"), custom, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	extracted := ExtractCustomSections(config1)
	config2, err := Generate(blocks, testToolchain(t), detected("python"), extracted, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if config1 != config2 {
		t.Error("roundtrip should produce identical output")
	}
}

// A repo writes its own top-level keys by hand, and its ci: names the hooks CI
// skips, so `forge repos apply precommit` keeps each key whole and once. The
// cases are a ci: list holding a skip reason at column zero, a flow list closed
// at column zero, and a key a person put below the after:all section.
func TestARepoTopLevelKeySurvivesRegeneration(t *testing.T) {
	blocks := makeTestBlocks()
	after := "# > custom:after:all - Editor specs\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: editor-specs"
	commentedList := "ci:\n  skip:\n    - editor-specs\n# needs the local stack\n    - stack-e2e"
	flowList := "ci:\n  skip: [editor-specs,\n]"
	languages := "default_language_version:\n  python: python3.13"
	for name, c := range map[string]struct{ existing, key string }{
		"a ci: list with a column-zero comment, above repos": {
			"fail_fast: true\n" + commentedList + "\nrepos:\n\n" + after + "\n", commentedList,
		},
		"a ci: flow list closed at column zero, below after:all": {
			"fail_fast: true\nrepos:\n\n" + after + "\n\n" + flowList + "\n", flowList,
		},
		"default_language_version below after:all": {
			"fail_fast: true\nrepos:\n\n" + after + "\n" + languages + "\n", languages,
		},
	} {
		t.Run(name, func(t *testing.T) {
			keys, err := RepoTopLevelKeys(c.existing)
			if err != nil {
				t.Fatal(err)
			}
			config, err := Generate(blocks, testToolchain(t), detected("python"), ExtractCustomSections(c.existing),
				Observed{Versioning: Versioned, RepoTopLevelKeys: keys})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(config, c.key); got != 1 {
				t.Errorf("the key appears %d times, want 1:\n%s", got, config)
			}
			if _, err := ReadDeclared(config); err != nil {
				t.Fatalf("the config does not parse: %v\n%s", err, config)
			}
			if !contains(getHookIDs(config), "editor-specs") {
				t.Errorf("hooks = %v, want editor-specs kept", getHookIDs(config))
			}
		})
	}
}

// A comment inside a hook is not the end of it. Stripping that stops at one
// leaves the hook's remaining keys behind as invalid YAML.
func TestStripHooksKeepsCommentedHookWhole(t *testing.T) {
	content := strings.Join([]string{
		"  - repo: local",
		"    hooks:",
		"      - id: doomed",
		"        name: doomed",
		"        # why this entry is written the odd way",
		"        entry: echo hi",
		"        language: system",
		"      - id: survivor",
		"        entry: echo bye",
	}, "\n")

	got := StripHooksFromBlock(content, map[string]bool{"doomed": true})

	for _, gone := range []string{"doomed", "echo hi", "why this entry"} {
		if strings.Contains(got, gone) {
			t.Errorf("%q should have been stripped:\n%s", gone, got)
		}
	}
	if !strings.Contains(got, "id: survivor") || !strings.Contains(got, "echo bye") {
		t.Errorf("survivor hook damaged:\n%s", got)
	}
}

// A marker that is not the last thing in the file absorbs everything below it,
// hooks included, leaving the standard block with a bare `hooks:` key that
// pre-commit rejects.
func TestGenerateDropsRepoEntriesLeftWithoutHooks(t *testing.T) {
	blocks := makeTestBlocks()
	custom := map[string]string{
		"after:python-format": strings.Join([]string{
			"# > custom:after:python-format - Swallowed the block below it",
			"  - repo: local",
			"    hooks:",
			"      - id: ruff-format",
			"      - id: check-yaml",
			"      - id: check-toml",
		}, "\n"),
	}

	config, err := Generate(blocks, testToolchain(t), detected("python"), custom, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if regexp.MustCompile(`hooks:\n(\s*\n)*(#|\s*- repo:|$)`).MatchString(config) {
		t.Errorf("a repo entry was left with no hooks:\n%s", config)
	}
}

func TestSafetyCheckBlocksUnknownHooks(t *testing.T) {
	blocks := makeTestBlocks()
	configText := "repos:\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: check-yaml\n" +
		"      - id: devstats-capture\n" +
		"      - id: my-secret-hook\n"

	unknown, err := SafetyCheck(configText, blocks, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	unknownSet := make(map[string]bool)
	for _, id := range unknown {
		unknownSet[id] = true
	}

	if !unknownSet["devstats-capture"] {
		t.Error("devstats-capture should be unknown")
	}
	if !unknownSet["my-secret-hook"] {
		t.Error("my-secret-hook should be unknown")
	}
	if unknownSet["check-yaml"] {
		t.Error("check-yaml should be recognized")
	}
}

func TestSafetyCheckAllowsMarkedHooks(t *testing.T) {
	blocks := makeTestBlocks()
	configText := "repos:\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: unknown-hook\n"

	customSections := map[string]string{
		"after:all": "# > custom:after:all - Stuff\n  - repo: local\n    hooks:\n      - id: unknown-hook",
	}

	unknown, err := SafetyCheck(configText, blocks, nil, customSections)
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) > 0 {
		t.Errorf("a marked hook should be recognized, got %v", unknown)
	}
}

func TestSafetyCheckStillCatchesUnmarkedSiblings(t *testing.T) {
	blocks := makeTestBlocks()
	configText := "repos:\n" +
		"  - repo: local\n" +
		"    hooks:\n" +
		"      - id: marked-hook\n" +
		"      - id: forgotten-hook\n"

	customSections := map[string]string{
		"after:all": "# > custom:after:all - Stuff\n  - repo: local\n    hooks:\n      - id: marked-hook",
	}

	unknown, err := SafetyCheck(configText, blocks, nil, customSections)
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 1 || unknown[0] != "forgotten-hook" {
		t.Errorf("want [forgotten-hook], got %v", unknown)
	}
}

func TestCustomHooksNotDuplicatedInStandard(t *testing.T) {
	blocks := makeTestBlocks()
	custom := map[string]string{
		"after:python-format": "# > custom:after:python-format - Custom formatter\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: ruff-format\n" +
			"        name: custom ruff-format\n" +
			"        entry: custom-ruff",
	}

	config, err := Generate(blocks, testToolchain(t), detected("python"), custom, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	count := strings.Count(config, "id: ruff-format")
	if count != 1 {
		t.Errorf("expected 1 ruff-format, got %d", count)
	}
	if !strings.Contains(config, "custom-ruff") {
		t.Error("custom ruff entry should be present")
	}
}

// Integration tests using the real blocks from the forge repo.

// forgeBlocksDir locates the real blocks, which sit beside this package rather
// than inside it: precommit/ is the generator, pre-commit/ is what it composes.
//
// One `..`, not two. With two, this resolved a directory above the repo and
// realBlocks skipped every TestIntegration_ in this file — a green run
// asserting nothing about the blocks that actually ship.
func forgeBlocksDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(wd, "..", "pre-commit", "blocks")
}

func realBlocks(t *testing.T) fs.FS {
	t.Helper()
	dir := forgeBlocksDir(t)
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("blocks directory not found: %s", dir)
	}
	return os.DirFS(dir)
}

func TestIntegration_PythonRepo(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	genBlocks := getGeneratedBlocks(config)
	if !contains(genBlocks, "python-format") {
		t.Error("missing python-format block")
	}
	if !contains(genBlocks, "python-lint") {
		t.Error("missing python-lint block")
	}
	if contains(genBlocks, "go") {
		t.Error("go block should not be present")
	}

	hooks := getHookIDs(config)
	for _, id := range []string{"ruff-format", "ruff-check", "mypy", "uv-lock"} {
		if !contains(hooks, id) {
			t.Errorf("missing hook: %s", id)
		}
	}
}

// The marker hook goes where go-semantic-release cuts a Go module's releases.
// Under python-semantic-release its remedy cuts nothing, and a shell tool's
// major strands no install.
func TestTheMajorMarkerHookNeedsGoAndGoSemanticRelease(t *testing.T) {
	cases := []struct {
		name     string
		declared *config.Toolchain
		observed Observed
		want     bool
	}{
		{"go, released by go-semantic-release", detected("go"), Observed{Versioning: Versioned, GoSemanticRelease: true}, true},
		{"go, released by something else", detected("go"), Observed{Versioning: Versioned}, false},
		{"shell, released by go-semantic-release", detected("shell"), Observed{Versioning: Versioned, GoSemanticRelease: true}, false},
		{"go, unversioned", detected("go"), Observed{Versioning: Unversioned, GoSemanticRelease: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			generated, err := Generate(realBlocks(t), testToolchain(t), tc.declared, nil, tc.observed)
			if err != nil {
				t.Fatal(err)
			}
			if got := contains(getHookIDs(generated), "no-major-release-marker"); got != tc.want {
				t.Errorf("marker hook present = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIntegration_GoRepo(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("go"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	genBlocks := getGeneratedBlocks(config)
	if !contains(genBlocks, "go") {
		t.Error("missing go block")
	}
	if contains(genBlocks, "python-format") {
		t.Error("python block should not be present")
	}

	hooks := getHookIDs(config)
	for _, want := range []string{"gofumpt", "golangci-lint", "go-vet-repo-mod"} {
		if !contains(hooks, want) {
			t.Errorf("missing %s hook", want)
		}
	}
}

// gofumpt and golangci-lint install the declared module rather than running
// the copy on PATH, and each runs over a whole declared module from inside it,
// as CI does.
func TestIntegration_GoLintRunsPerModuleAtTheDeclaredRelease(t *testing.T) {
	config, err := Generate(realBlocks(t), testToolchain(t), at("go", "api", "go", "cli"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	hooks := getHookIDs(config)
	for _, want := range []string{"gofumpt-api", "gofumpt-cli", "golangci-lint-api", "golangci-lint-cli"} {
		if !contains(hooks, want) {
			t.Errorf("missing %s: %v", want, hooks)
		}
	}
	for _, want := range []string{
		"cd api && exec gofumpt -l -w .",
		"cd cli && exec gofumpt -l -w .",
		"cd api && cpus=",
		"cd cli && cpus=",
		"- mvdan.cc/gofumpt@fixture-gofumpt\n",
		"- github.com/golangci/golangci-lint/v2/cmd/golangci-lint@fixture-golangci-lint\n",
	} {
		if !strings.Contains(config, want) {
			t.Errorf("config lacks %q:\n%s", want, config)
		}
	}
}

// The block names no directory; the declaration does. A repo with its frontend
// in web/ must get hooks that enter web/, not the block author's frontend/.
func TestIntegration_VueHooksEnterTheDeclaredDirectory(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), at("vue", "web"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(config, "cd web &&") {
		t.Error("vue hooks should cd into the declared directory")
	}
	if strings.Contains(config, "cd frontend &&") {
		t.Error("vue hooks should not reference the block's example directory")
	}
	if !strings.Contains(config, `'^web/.*\.(vue|js|ts|jsx|tsx)$'`) {
		t.Errorf("files: pattern should be anchored to the declared directory:\n%s", config)
	}
	if strings.Contains(config, "{{") {
		t.Error("unexpanded placeholder in generated config")
	}
}

// A root component has no path prefix to anchor with: "^\./" matches nothing
// pre-commit ever passes.
func TestIntegration_RootComponentDropsThePathAnchor(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("vue"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(config, `'^./`) {
		t.Errorf("root component should not anchor on ./:\n%s", config)
	}
	if !strings.Contains(config, `'^.*\.(vue|js|ts|jsx|tsx)$'`) {
		t.Errorf("root component should match unanchored:\n%s", config)
	}
}

// Two frontends in one repo need distinguishable hooks — pre-commit reports
// failures by hook name, and two called vue-eslint name nothing.
func TestIntegration_MultipleComponentsGetSuffixedHooks(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), at("vue", "client", "node", "server"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	hooks := getHookIDs(config)
	for _, id := range []string{"vue-eslint-client", "vue-eslint-server"} {
		if !contains(hooks, id) {
			t.Errorf("missing hook %s, got %v", id, hooks)
		}
	}
	if contains(hooks, "vue-eslint") {
		t.Error("unsuffixed hook should not survive alongside suffixed ones")
	}
}

// The Go hooks walk every go.mod in the repo, so two modules must not produce
// two identical copies of the block.
func TestIntegration_IdenticalRendersCollapse(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), at("go", "api", "go", "cli"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	hooks := getHookIDs(config)
	count := 0
	for _, id := range hooks {
		if id == "go-vet-repo-mod" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("go-vet-repo-mod appears %d times, want 1: %v", count, hooks)
	}
}

// The SQL block is gated by a declared dialect, not by a component — a repo's
// .sql files have no build directory of their own, and nothing about them says
// postgres rather than sqlite.
func TestIntegration_SQLBlockFollowsTheDeclaredDialect(t *testing.T) {
	blocks := realBlocks(t)

	withDialect := &config.Toolchain{SQLDialect: "postgres"}
	config, err := Generate(blocks, testToolchain(t), withDialect, nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(getHookIDs(config), "sqlfluff-lint") {
		t.Error("a declared dialect should pull in the SQL block")
	}
	if !strings.Contains(config, "--dialect, \"postgres\"") {
		t.Errorf("the declared dialect should reach the hook args:\n%s", config)
	}

	without, err := Generate(blocks, testToolchain(t), detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if contains(getHookIDs(without), "sqlfluff-lint") {
		t.Error("no declared dialect should mean no SQL block")
	}
}

// A declared Swift component keeps codespell off `inout`, Swift's keyword, and a
// repo declaring no Swift keeps the args every repo has.
func TestIntegration_CodespellIgnoresTheDeclaredStacksKeywords(t *testing.T) {
	blocks := realBlocks(t)
	base := "args: ['-H', '--builtin', 'clear,rare', '--uri-ignore-words-list=*'"

	swift, err := Generate(blocks, testToolchain(t), at("python", ".", "swift", "ios", "swift", "ios/Kit"), nil,
		Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(swift, base+", '--ignore-words-list=inout']") {
		t.Errorf("a swift component should add inout to codespell's ignored words once:\n%s", swift)
	}

	python, err := Generate(blocks, testToolchain(t), detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(python, base+"]") {
		t.Errorf("a repo with no swift component should keep codespell's base args:\n%s", python)
	}
}

// The strict build goes only where a mkdocs component is declared, and builds
// the site from that component's directory.
func TestIntegration_MkDocsBuildFollowsTheDeclaredComponent(t *testing.T) {
	blocks := realBlocks(t)

	site, err := Generate(blocks, testToolchain(t), at("python", ".", "mkdocs", "site"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- id: mkdocs-strict\n",
		"entry: uv run --directory site --all-packages --all-extras --all-groups python -m mkdocs build --strict\n",
		`files: '^site/(docs/|mkdocs\.yml$)'`,
	} {
		if !strings.Contains(site, want) {
			t.Errorf("config lacks %q:\n%s", want, site)
		}
	}

	without, err := Generate(blocks, testToolchain(t), detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if contains(getGeneratedBlocks(without), "mkdocs") {
		t.Errorf("no declared mkdocs component should mean no mkdocs block:\n%s", without)
	}
}

func TestIntegration_FullStack(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("python", "go", "rust", "lua", "vue", "docker", "actions", "terraform"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	genBlocks := getGeneratedBlocks(config)
	for _, name := range []string{"python-format", "python-lint", "go", "rust", "lua", "vue", "docker", "github-actions", "terraform"} {
		if !contains(genBlocks, name) {
			t.Errorf("missing block: %s", name)
		}
	}
}

func TestIntegration_GenericOnly(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected(), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	genBlocks := getGeneratedBlocks(config)
	for _, name := range []string{"conventional-commits", "file-checks", "markdown", "shell", "codespell"} {
		if !contains(genBlocks, name) {
			t.Errorf("missing generic block: %s", name)
		}
	}
	for _, name := range []string{"python-format", "python-lint", "go", "vue", "docker", "terraform"} {
		if contains(genBlocks, name) {
			t.Errorf("block should not be present: %s", name)
		}
	}
}

// A target git does not version gets everything a repo does except the two
// blocks that hook a commit. Left in, they would be hooks that can never fire —
// and nothing would report it, because uninstalledHooks finds no missing stages
// when there is no .git to install them into.
func TestIntegration_UnversionedOmitsTheCommitStageBlock(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("python", "shell"), nil, Observed{Versioning: Unversioned})
	if err != nil {
		t.Fatal(err)
	}

	genBlocks := getGeneratedBlocks(config)
	if contains(genBlocks, "conventional-commits") {
		t.Error("commit-stage block conventional-commits was generated for a target with no git")
	}
	for _, name := range []string{"file-checks", "markdown", "shell", "codespell", "python-format", "python-lint"} {
		if !contains(genBlocks, name) {
			t.Errorf("missing block: %s", name)
		}
	}

	// default_stages is the only stages: line left. Any other one names a stage
	// no hook here can reach.
	for _, line := range strings.Split(config, "\n") {
		if strings.Contains(line, "stages:") && !strings.Contains(line, "default_stages") {
			t.Errorf("a stage survived that cannot fire without git: %s", strings.TrimSpace(line))
		}
	}
}

// The same declaration in a repo keeps it. This is the half that proves git
// gates the block rather than suppressing it everywhere.
func TestIntegration_VersionedKeepsTheCommitStageBlock(t *testing.T) {
	blocks := realBlocks(t)
	config, err := Generate(blocks, testToolchain(t), detected("python", "shell"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	if !contains(getGeneratedBlocks(config), "conventional-commits") {
		t.Error("missing block: conventional-commits")
	}
	if !contains(getHookIDs(config), "conventional-pre-commit") {
		t.Error("missing hook: conventional-pre-commit")
	}
}

var integrationStacks = []struct {
	name       string
	components *config.Toolchain
}{
	{"python", detected("python")},
	{"go", detected("go")},
	{"full", detected("python", "go", "vue", "rust", "lua", "docker", "actions", "terraform", "mkdocs")},
	{"multi-vue", at("vue", "client", "node", "server")},
	{"nested-kubernetes", at("kubernetes", "deploy", "kubernetes", "deploy/runs")},
	{"compose-projects", &config.Toolchain{
		Components:      []config.Component{{Stack: "docker", Dir: "."}},
		ComposeProjects: []config.ComposeProject{{Files: []string{"docker-compose.yml", "docker-compose.dev.yml"}, EnvFile: "tests/testing.env"}},
	}},
	{"openapi-specs", &config.Toolchain{
		Components:   []config.Component{{Stack: "go", Dir: "."}},
		OpenAPISpecs: []config.OpenAPISpec{{Path: "openapi.json"}, {Path: "daemon/openapi.json", ReleaseTags: "v*", ComparePushesWithRelease: true}},
	}},
	{"empty", detected()},
}

// The checks pin hook ids by matching text, which a config indented one level
// wrong still passes. pre-commit then refuses the file at its next commit.
func TestIntegration_EveryStackRendersValidYAML(t *testing.T) {
	blocks := realBlocks(t)
	for _, tc := range integrationStacks {
		t.Run(tc.name, func(t *testing.T) {
			config, err := Generate(blocks, testToolchain(t), tc.components, nil, Observed{Versioning: Versioned})
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Repos []map[string]any `yaml:"repos"`
			}
			if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
				t.Fatalf("the generated config is not YAML: %v\n%s", err, config)
			}
			if len(parsed.Repos) == 0 {
				t.Errorf("the generated config parses to no repos:\n%s", config)
			}
		})
	}
}

func TestIntegration_NoDuplicateHookIDs(t *testing.T) {
	blocks := realBlocks(t)
	for _, tc := range integrationStacks {
		t.Run(tc.name, func(t *testing.T) {
			config, err := Generate(blocks, testToolchain(t), tc.components, nil, Observed{Versioning: Versioned})
			if err != nil {
				t.Fatal(err)
			}
			hooks := getHookIDs(config)
			seen := make(map[string]int)
			for _, id := range hooks {
				seen[id]++
			}
			for id, count := range seen {
				if count > 1 {
					t.Errorf("duplicate hook ID: %s (appears %d times)", id, count)
				}
			}
		})
	}
}

func TestIntegration_CustomBetweenBlocks(t *testing.T) {
	blocks := realBlocks(t)
	custom := map[string]string{
		"after:go": "# > custom:after:go - Script tests\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: my-test-runner\n" +
			"        name: test runner\n" +
			"        entry: ./run_tests.sh\n" +
			"        language: system\n" +
			"        pass_filenames: false",
	}

	config, err := Generate(blocks, testToolchain(t), detected("go", "actions"), custom, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}

	hooks := getHookIDs(config)
	if !contains(hooks, "my-test-runner") {
		t.Fatal("custom hook not found")
	}
	if !contains(hooks, "go-test-repo-mod") {
		t.Fatal("go hook not found")
	}
	if !contains(hooks, "jactionlint") {
		t.Fatal("jactionlint hook not found")
	}

	if indexOf(hooks, "go-test-repo-mod") >= indexOf(hooks, "my-test-runner") {
		t.Error("my-test-runner should be after go hooks")
	}
	if indexOf(hooks, "my-test-runner") >= indexOf(hooks, "jactionlint") {
		t.Error("my-test-runner should be before jactionlint")
	}

	// Roundtrip
	extracted := ExtractCustomSections(config)
	config2, err := Generate(blocks, testToolchain(t), detected("go", "actions"), extracted, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	if config != config2 {
		t.Error("roundtrip produced different output")
	}
}

// testToolchain loads the real manifest. Unit tests using fstest.MapFS blocks
// carry repo URLs the manifest does not manage, which ApplyRevs leaves alone —
// exactly the behavior an unmanaged repo should get.
func testToolchain(t *testing.T) *toolchain.Toolchain {
	t.Helper()
	manifest, err := toolchain.Load(os.DirFS("../toolchain/testdata"))
	if err != nil {
		t.Fatalf("toolchain.Load: %v", err)
	}
	return manifest
}

// A rev the versions file cannot fill would reach pre-commit as `{{pin}}`, which
// it rejects at install on every machine at once.
func TestGenerateRefusesAPinTheManifestCannotFill(t *testing.T) {
	manifest := testToolchain(t)
	var kept []toolchain.Hook
	for _, hook := range manifest.Hooks {
		if hook.Repo != "https://github.com/datapointchris/refcheck" {
			kept = append(kept, hook)
		}
	}
	manifest.Hooks = kept

	_, err := Generate(os.DirFS("../pre-commit/blocks"), manifest, detected("go"), nil, Observed{Versioning: Versioned})
	if err == nil || !strings.Contains(err.Error(), "datapointchris/refcheck") {
		t.Fatalf("Generate = %v, want a refusal naming the refcheck repo", err)
	}
}

// StyLua's cargo hook parses Lua 5.1 only, so a goto label, which Neovim's
// LuaJIT runs, failed every commit touching it. A Lua repo installs the release
// binary instead, at the release the StyLua rev declares, and a raised rev
// moves it.
func TestALuaRepoInstallsStyLuasReleaseAtTheDeclaredRev(t *testing.T) {
	manifest := testToolchain(t)
	for i, hook := range manifest.Hooks {
		if hook.Repo == "https://github.com/JohnnyMorganz/StyLua" {
			manifest.Hooks[i].Rev = "v9.9.9"
		}
	}

	config, err := Generate(os.DirFS("../pre-commit/blocks"), manifest, detected("lua"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if want := `- "@johnnymorganz/stylua-bin@9.9.9"`; !strings.Contains(config, want) {
		t.Errorf("the lua config does not install %s:\n%s", want, config)
	}
	if strings.Contains(config, "repo: https://github.com/JohnnyMorganz/StyLua") {
		t.Error("the lua config still runs StyLua's cargo hook")
	}
}

func TestGeneratedConfigCarriesToolchainVersion(t *testing.T) {
	manifest := testToolchain(t)
	blocks := os.DirFS("../pre-commit/blocks")

	config, err := Generate(blocks, manifest, detected("go"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	want := fmt.Sprintf("# forge-toolchain: %d", manifest.Version)
	if !strings.HasPrefix(config, want) {
		t.Errorf("config must start with %q, got %q", want, strings.SplitN(config, "\n", 2)[0])
	}
}

// A repo whose category renders in several directories gets suffixed hook ids,
// which appear in no block file. The safety check compared against the raw
// blocks, so such a repo was rejected by its own generated config on the second
// sync and could never move off the version that produced it.
func TestSafetyCheckAcceptsItsOwnSuffixedHooks(t *testing.T) {
	// A block carrying {{dir}} renders differently per directory, which is what
	// triggers suffixing; the Go block runs repo-wide and collapses instead.
	blocks := makeTestBlocks()
	blocks["50-vue.yml"] = &fstest.MapFile{
		Data: []byte("  # Vue\n" +
			"  - repo: local\n" +
			"    hooks:\n" +
			"      - id: vue-eslint\n" +
			"        entry: bash -c 'cd {{dir}} && npm run lint'\n"),
	}
	declared := at("vue", "client", "node", "server")

	generated, err := Generate(blocks, testToolchain(t), declared, nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(generated, "vue-eslint-client") {
		t.Fatalf("expected suffixed ids in a multi-directory render, got:\n%s", generated)
	}

	unknown, err := SafetyCheck(generated, blocks, declared, nil)
	if err != nil {
		t.Fatalf("SafetyCheck: %v", err)
	}
	if len(unknown) > 0 {
		t.Errorf("generated config rejected by its own safety check: %v", unknown)
	}

	// The widening is built from declared directories, so an unrelated hook that
	// merely starts with a standard id is still reported.
	stray := "repos:\n  - repo: local\n    hooks:\n      - id: vue-eslint-elsewhere\n"
	unknown, err = SafetyCheck(stray, blocks, declared, nil)
	if err != nil {
		t.Fatalf("SafetyCheck: %v", err)
	}
	if len(unknown) != 1 || unknown[0] != "vue-eslint-elsewhere" {
		t.Errorf("an undeclared suffix should still be unknown, got %v", unknown)
	}

	// A root component beside a nested one keeps its standard ids, so the check
	// accepts it without a suffix that names no directory.
	declared = at("node", ".", "node", "client")
	generated, err = Generate(blocks, testToolchain(t), declared, nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if hooks := getHookIDs(generated); !contains(hooks, "vue-eslint") || !contains(hooks, "vue-eslint-client") {
		t.Fatalf("expected vue-eslint and vue-eslint-client beside a root component, got %v", hooks)
	}
	unknown, err = SafetyCheck(generated, blocks, declared, nil)
	if err != nil {
		t.Fatalf("SafetyCheck: %v", err)
	}
	if len(unknown) > 0 {
		t.Errorf("a root component's hooks rejected by the safety check: %v", unknown)
	}
}

func TestGenerateEmitsDeclaredExclude(t *testing.T) {
	manifest := testToolchain(t)
	blocks := os.DirFS("../pre-commit/blocks")

	declared := detected("python")
	declared.Exclude = "^tests/fixtures/"

	config, err := Generate(blocks, manifest, declared, nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if !strings.Contains(config, "\nexclude: ^tests/fixtures/\n") {
		t.Error("declared exclude should appear as pre-commit's top-level exclude")
	}
	// It has to precede repos:, or pre-commit reads it as part of a hook entry.
	if strings.Index(config, "exclude:") > strings.Index(config, "repos:") {
		t.Error("exclude must be emitted before repos:")
	}

	bare, err := Generate(blocks, manifest, detected("python"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(bare, "\nexclude:") {
		t.Error("a repo declaring no exclude should get no top-level exclude")
	}
}

// Check is what the can-generate die uses to tell a clean sync from one that
// would abort. A hook no standard block provides must keep failing it — the fix
// is a marker, not silently dropping the hook's coverage.
func TestCheckReportsOnlyUnmarkedNonStandardHooks(t *testing.T) {
	// Absolute before any Chdir — a relative DirFS resolves lazily and would
	// point at the temp dir instead.
	blocksDir, err := filepath.Abs("../pre-commit/blocks")
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	blocks := os.DirFS(blocksDir)

	t.Run("aliased hook is not reported", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeConfig(t, "repos:\n  - repo: local\n    hooks:\n      - id: eslint\n")

		unknown, err := Check(blocks, nil)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if len(unknown) != 0 {
			t.Errorf("eslint is replaced by vue-eslint and should not abort, got %v", unknown)
		}
	})

	t.Run("genuinely custom hook is reported", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeConfig(t, "repos:\n  - repo: local\n    hooks:\n      - id: sqlc-diff\n")

		unknown, err := Check(blocks, nil)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		if len(unknown) != 1 || unknown[0] != "sqlc-diff" {
			t.Errorf("Check() = %v, want [sqlc-diff]", unknown)
		}
	})

	t.Run("marked custom hook is not reported", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeConfig(t, "repos:\n  - repo: local\n    hooks:\n      - id: x\n\n# > custom:after:all - project hooks\n  - repo: local\n    hooks:\n      - id: sqlc-diff\n")

		unknown, err := Check(blocks, nil)
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, id := range unknown {
			if id == "sqlc-diff" {
				t.Error("a marked hook must not abort")
			}
		}
	})
}

func writeConfig(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(".pre-commit-config.yaml", []byte(content), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}
}

// A custom section naming a declared repo would keep its own rev through
// every bump, a second copy of the pin nothing reads.
func TestACustomSectionTakesTheDeclaredRev(t *testing.T) {
	manifest := &toolchain.Toolchain{Version: 1, Hooks: []toolchain.Hook{{Repo: "https://example.com/ruff", Rev: "v9"}}}
	custom := map[string]string{"after:all": "# > custom:after:all - scripts in tools/\n" +
		"  - repo: https://example.com/ruff\n" +
		"    rev: v1\n" +
		"    hooks:\n" +
		"      - id: ruff-check\n" +
		"        alias: ruff-check-tools\n"}

	config, err := Generate(makeTestBlocks(), manifest, &config.Toolchain{}, custom, Observed{Versioning: Unversioned})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(config, "rev: v9") || strings.Contains(config, "rev: v1") {
		t.Errorf("the custom section kept its own rev:\n%s", config)
	}
}
