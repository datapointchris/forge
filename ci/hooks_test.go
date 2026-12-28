package ci

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
)

// owedConfig renders the real pre-commit blocks for these components, as the
// precommit die would for a versioned repo.
func owedConfig(t *testing.T, components []config.Component, scripts ...string) string {
	t.Helper()
	cfg, err := precommit.Generate(os.DirFS("../pre-commit/blocks"), testManifest(t),
		&config.Toolchain{Components: components}, nil,
		precommit.Observed{Versioning: precommit.Versioned, Scripts: scripts})
	if err != nil {
		t.Fatalf("precommit.Generate: %v", err)
	}
	return cfg
}

// generateFor is the workflow for these components, with the pre-commit config
// the precommit die owes them committed, and every job kept whole in it.
func generateFor(t *testing.T, components []config.Component) string {
	t.Helper()
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, owedConfig(t, components), keepWhole(components, nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return workflow
}

var nextJobRE = regexp.MustCompile(`(?m)^  [A-Za-z0-9_-]+:\s*$`)

// jobSteps is the named job's text, up to the next job.
func jobSteps(workflow, job string) string {
	_, steps, found := strings.Cut(workflow, "\n  "+job+":\n")
	if !found {
		return ""
	}
	if next := nextJobRE.FindStringIndex(steps); next != nil {
		return steps[:next[0]]
	}
	return steps
}

// Every hook a standard block carries at the pre-commit stage, whatever its
// stack, is one HooksToRun lists, except a hook whose verdict depends on the box.
func TestTheHooksJobRunsEveryHookAStandardBlockCarries(t *testing.T) {
	var components []config.Component
	for _, stack := range config.Stacks {
		components = append(components, config.Component{Stack: stack, Dir: "."})
	}
	declared := &config.Toolchain{
		Components:      components,
		SQLDialect:      "postgres",
		ComposeProjects: []config.ComposeProject{{Files: []string{"compose.yml"}, EnvFile: "compose.env"}},
		OpenAPISpecs:    []config.OpenAPISpec{{Path: "openapi.json"}},
	}
	cfg, err := precommit.Generate(os.DirFS("../pre-commit/blocks"), testManifest(t), declared, nil,
		precommit.Observed{Versioning: precommit.Versioned, Scripts: []string{"bin/tool"}, GoSemanticRelease: true})
	if err != nil {
		t.Fatalf("precommit.Generate: %v", err)
	}
	got, err := HooksToRun(cfg)
	if err != nil {
		t.Fatal(err)
	}
	blocks := map[string]bool{}
	for _, hook := range precommit.GeneratedHooks(cfg) {
		blocks[hook.Block] = true
		atCommit := len(hook.Stages) == 0 || slices.Contains(hook.Stages, "pre-commit")
		want := atCommit && !slices.Contains(answersFromTheBox, hook.ID)
		if want != slices.Contains(got, hook.ID) {
			t.Errorf("%s from %s: run = %v, want %v", hook.ID, hook.Block, !want, want)
		}
	}
	entries, err := os.ReadDir("../pre-commit/blocks")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := precommit.BlockName(entry.Name()); !blocks[name] {
			t.Errorf("the config renders nothing from %s, so its hooks go unchecked", name)
		}
	}
}

// ownHooks is a repo's own custom section: one hook CI runs, one its ci: skip
// names because it needs a workstation, and one at another stage.
const ownHooks = "# > custom:after:all - the repo's own checks\n" +
	"  - repo: local\n" +
	"    hooks:\n" +
	"      - id: generated-code-current\n" +
	"        name: generated code is current\n" +
	"        entry: ./check-generated\n" +
	"        language: system\n" +
	"        pass_filenames: false\n" +
	"      - id: editor-specs\n" +
	"        name: editor specs\n" +
	"        entry: nvim --headless -l specs.lua\n" +
	"        language: system\n" +
	"        pass_filenames: false\n" +
	"      - id: stats-after-commit\n" +
	"        name: stats after commit\n" +
	"        entry: ./collect-stats\n" +
	"        language: system\n" +
	"        stages: [post-commit]"

// The thin caller passes the shared hooks job a repo's own hook beside the
// standard ones, and leaves out an id its ci: skip names, as pre-commit.ci does.
func TestTheCallerPassesTheRepoOwnHooksLessItsCISkip(t *testing.T) {
	components := comps("python", ".")
	cfg, err := precommit.Generate(os.DirFS("../pre-commit/blocks"), testManifest(t),
		&config.Toolchain{Components: components}, map[string]string{"after:all": ownHooks},
		precommit.Observed{Versioning: precommit.Versioned, RepoTopLevelKeys: "ci:\n  # Drives a headless editor.\n  skip: [editor-specs]"})
	if err != nil {
		t.Fatalf("precommit.Generate: %v", err)
	}
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, cfg, nil, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	hooks := inputOf(workflow, "hooks")
	for _, want := range []string{`"generated-code-current"`, `"ruff-format"`} {
		if !strings.Contains(hooks, want) {
			t.Errorf("hooks input %s lacks %s", hooks, want)
		}
	}
	for _, unwanted := range []string{`"editor-specs"`, `"stats-after-commit"`} {
		if strings.Contains(hooks, unwanted) {
			t.Errorf("hooks input %s holds %s", hooks, unwanted)
		}
	}
}

// ruff-format's id also selects the scripts hook, which carries it under an
// alias, so running both selectors would run that hook twice.
func TestAnAliasedHookRunsUnderItsID(t *testing.T) {
	got, err := HooksToRun(owedConfig(t, comps("python", "."), "bin/tool"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "ruff-format") || slices.Contains(got, "ruff-format-scripts") {
		t.Errorf("hooks = %v, want ruff-format and not ruff-format-scripts", got)
	}
}

// The go job's whole suite holds the go-test hook's -short run, so CI runs
// those tests once.
func TestTheHooksJobLeavesTheShortGoTestsToTheGoJob(t *testing.T) {
	workflow := generateFor(t, comps("go", "."))
	if hooks := jobSteps(workflow, HooksJob); strings.Contains(hooks, "go-test-repo-mod") || !strings.Contains(hooks, "go-vet-repo-mod") {
		t.Errorf("hooks job should run go-vet-repo-mod and not go-test-repo-mod:\n%s", hooks)
	}
	if !strings.Contains(jobSteps(workflow, "go"), "go test ./...") {
		t.Error("the go job no longer runs the whole suite, so the hooks job must run go-test-repo-mod again")
	}
}

// The tekwizely Go hooks call the go on PATH, so a Go repo's hooks job sets up
// each module's toolchain, as its go job does.
func TestTheHooksJobSetsUpGoForEachModule(t *testing.T) {
	hooks := jobSteps(generateFor(t, comps("go", "api", "go", "cli")), HooksJob)
	for _, module := range []string{"api", "cli"} {
		if !strings.Contains(hooks, `go-version-file: "`+module+`/go.mod"`) {
			t.Errorf("no Go set up from %s/go.mod:\n%s", module, hooks)
		}
	}
}

// The vue hooks run npm scripts inside the component, so each component's
// packages are installed in the hooks job too.
func TestTheHooksJobInstallsEveryNodeComponent(t *testing.T) {
	hooks := jobSteps(generateFor(t, comps("vue", "web", "node", "server")), HooksJob)
	for _, dir := range []string{"web", "server"} {
		if !strings.Contains(hooks, `working-directory: "`+dir+`"`) {
			t.Errorf("no install in %s:\n%s", dir, hooks)
		}
	}
	if !strings.Contains(hooks, "node-version-file: .nvmrc") {
		t.Errorf("no Node set up:\n%s", hooks)
	}
}

// setup-terraform names no directory, so two components render it identically.
func TestTwoComponentsRenderingOneSetupGetItOnce(t *testing.T) {
	hooks := jobSteps(generateFor(t, comps("terraform", "infra", "terraform", "modules/net")), HooksJob)
	if got := strings.Count(hooks, "hashicorp/setup-terraform@"); got != 1 {
		t.Errorf("setup-terraform appears %d times, want 1:\n%s", got, hooks)
	}
}

// Docker has no CI block, so the hooks job is the only job a docker-only repo
// gets.
func TestAStackWithNoCIBlockStillGetsItsHooksRun(t *testing.T) {
	workflow := generateFor(t, comps("docker", "."))
	if !strings.Contains(jobSteps(workflow, HooksJob), "- name: pre-commit run hadolint\n") {
		t.Errorf("no hooks job running hadolint:\n%s", workflow)
	}
}

// A caller that keeps its jobs whole keeps the hooks job too, unless the repo
// has no pre-commit config for it to run.
func TestARepoWithNoPreCommitConfigGetsNoHooksJob(t *testing.T) {
	components := comps("go", ".")
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", keepWhole(components, nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(workflow, "\n  hooks:\n") {
		t.Errorf("a hooks job with nothing to run:\n%s", workflow)
	}
	if hooks := inputOf(workflow, "hooks"); hooks != "" {
		t.Errorf("hooks input = %q, want none", hooks)
	}
}

// after:all closes the file rather than a job, so no workflow can orphan it.
func TestOnlyASectionBesideAMissingJobIsOrphaned(t *testing.T) {
	components := comps("shell", ".", "go", ".")
	sections := map[string]string{
		"before:shell": "      - run: echo yq\n",
		"before:hooks": "      - run: echo yq\n",
		"after:go":     "      - run: echo done\n",
		"after:all":    "  done:\n    runs-on: ubuntu-26.04\n    steps:\n      - run: echo done\n",
	}
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, owedConfig(t, components), sections, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if got := OrphanedSections(sections, workflow); !slices.Equal(got, []string{"before:shell"}) {
		t.Errorf("OrphanedSections = %v, want [before:shell]", got)
	}
}

// A node component lints with the vue block's hooks, and builds and tests in the vue job.
func TestANodeComponentGetsTheVueJob(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("node", "server"), "", keepWhole(comps("node", "server"), nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	vue := jobSteps(workflow, "node-server")
	for _, want := range []string{"working-directory: server", "npm run build", `npm run "$script"`} {
		if !strings.Contains(vue, want) {
			t.Errorf("node job lacks %q:\n%s", want, workflow)
		}
	}
}
