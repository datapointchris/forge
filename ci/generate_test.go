package ci

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/toolchain"
)

func testManifest(t *testing.T) *toolchain.Toolchain {
	t.Helper()
	manifest, err := toolchain.Load(os.DirFS("../toolchain/testdata"))
	if err != nil {
		t.Fatalf("toolchain.Load: %v", err)
	}
	return manifest
}

// hostedRunner is the hosted image the fixture declaration pins.
func hostedRunner(t *testing.T) Runner {
	t.Helper()
	return Hosted(testManifest(t))
}

func comps(pairs ...string) []config.Component {
	var components []config.Component
	for i := 0; i < len(pairs); i += 2 {
		components = append(components, config.Component{Stack: pairs[i], Dir: pairs[i+1]})
	}
	return components
}

// keepWhole is custom plus a section holding only its marker before each
// component's job and the hooks job, so Generate keeps every one of them whole
// in the caller, as it does a job holding a repo's own steps.
func keepWhole(components []config.Component, custom map[string]string) map[string]string {
	kept := maps.Clone(custom)
	if kept == nil {
		kept = map[string]string{}
	}
	jobs := []string{HooksJob}
	for _, component := range components {
		jobs = append(jobs, JobName(component))
	}
	for _, job := range jobs {
		if _, ok := kept["before:"+job]; !ok {
			kept["before:"+job] = "      # > custom:before:" + job + " - kept whole"
		}
	}
	return kept
}

// A repo can hold api/ and cli/ as separate Go modules. One serial job would
// hide which failed and make them share a setup step.
func TestGenerateEmitsAJobPerComponent(t *testing.T) {
	components := comps("go", "api", "go", "cli", "vue", "web")
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", keepWhole(components, nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, job := range []string{
		"  go-api:\n    name: \"Go tests and vulnerabilities in api\"\n",
		"  go-cli:\n    name: \"Go tests and vulnerabilities in cli\"\n",
		"  vue-web:\n    name: \"Vue build and tests in web\"\n",
	} {
		if !strings.Contains(workflow, job) {
			t.Errorf("missing job %q:\n%s", job, workflow)
		}
	}
	for _, dir := range []string{"        working-directory: api", "        working-directory: cli", "        working-directory: web"} {
		if !strings.Contains(workflow, dir) {
			t.Errorf("missing %q", dir)
		}
	}

	// Action inputs resolve from the workspace root, not working-directory, so
	// {{dir}} must have been expanded to the component path.
	if !strings.Contains(workflow, `go-version-file: "api/go.mod"`) {
		t.Errorf("{{dir}} not expanded in an action input:\n%s", workflow)
	}
	// setup-go looks for the cache key's file at the workspace root unless told
	// otherwise, and finds none for a module below it.
	for _, dir := range []string{"api", "cli"} {
		if !strings.Contains(workflow, `cache-dependency-path: "`+dir+`/go.sum"`) {
			t.Errorf("go-%s restores its cache from no dependency file:\n%s", dir, workflow)
		}
	}
	if strings.Contains(workflow, "{{dir}}") {
		t.Error("unexpanded {{dir}} placeholder left in output")
	}
	// Every job needs its own checkout, because jobs do not share a workspace.
	if got := strings.Count(workflow, "actions/checkout@"); got != 3 {
		t.Errorf("checkout appears %d times, want 3 (one per job)", got)
	}
}

// Development is trunk-based, so pull_request alone would mean the workflow
// almost never runs, and workflow_call only fires for a repo whose release
// pipeline gates on it. Seven repos had no repo-wide lint at all; generating
// them a workflow with no reachable trigger would have looked like a fix.
func TestGenerateRunsOnPushToMain(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", ""), "", nil, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, trigger := range []string{"  push:\n    branches: [main]", "  pull_request:", "  workflow_call:"} {
		if !strings.Contains(workflow, trigger) {
			t.Errorf("missing trigger %q:\n%s", trigger, workflow)
		}
	}
}

// Where a release gates on this workflow it already runs on a push to main, so
// emitting push here runs every job twice for one commit.
func TestGenerateOmitsPushWhenTheReleaseGatesOnIt(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", ""), "", nil, Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if strings.Contains(workflow, "  push:") {
		t.Errorf("push trigger duplicates the release run:\n%s", workflow)
	}
	// workflow_call is what covers main once push is gone. Losing it would leave
	// a release gating on a workflow it cannot call.
	for _, trigger := range []string{"  pull_request:", "  workflow_call:"} {
		if !strings.Contains(workflow, trigger) {
			t.Errorf("missing trigger %q:\n%s", trigger, workflow)
		}
	}
}

func TestReleaseGatesOnValidate(t *testing.T) {
	const gate = "jobs:\n  validate:\n    uses: ./.github/workflows/validate.yml\n"

	cases := []struct {
		name      string
		workflows map[string]string
		want      ReleaseGating
	}{
		{"no workflows at all", nil, Ungated},
		{
			"release.yml gates on the generated workflow",
			map[string]string{"release.yml": gate},
			Gated,
		},
		{
			// A repo shipping a nested CLI gates from release-cli.yml, so
			// matching release.yml alone missed every one of them.
			"a differently-named release workflow gates on it",
			map[string]string{"release-cli.yml": gate},
			Gated,
		},
		{
			"one of several workflows gates on it",
			map[string]string{
				"deploy-docs.yml": "jobs:\n  docs:\n    runs-on: ubuntu-latest\n",
				"release-cli.yml": gate,
			},
			Gated,
		},
		{
			// A release gating on a hand-written ci.yml gates nothing this
			// generator wrote, so validate.yml still needs its own push.
			"release gates on a hand-written ci.yml",
			map[string]string{"release.yml": "jobs:\n  validate:\n    uses: ./.github/workflows/ci.yml\n"},
			Ungated,
		},
		{
			"release exists but gates on nothing",
			map[string]string{"release.yml": "jobs:\n  release:\n    runs-on: ubuntu-latest\n"},
			Ungated,
		},
		{
			// The generated workflow documents the gating shape in its own
			// comments, and it never gates itself.
			"only the generated workflow names itself",
			map[string]string{"validate.yml": gate},
			Ungated,
		},
		{
			"a non-workflow file names it",
			map[string]string{"notes.md": gate},
			Ungated,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if tc.workflows != nil {
				if err := os.MkdirAll(workflowsDir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				for name, body := range tc.workflows {
					if err := os.WriteFile(filepath.Join(workflowsDir, name), []byte(body), 0o644); err != nil {
						t.Fatalf("write %s: %v", name, err)
					}
				}
			}
			if got := ReleaseGatesOnValidate("."); got != tc.want {
				t.Errorf("ReleaseGatesOnValidate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInvokesGoSemanticRelease(t *testing.T) {
	cases := []struct {
		name      string
		workflows map[string]string
		// unreadable names a workflow entry whose read fails.
		unreadable string
		want       bool
	}{
		{name: "no workflows at all", want: false},
		{
			name:      "a step uses the action",
			workflows: map[string]string{"release.yml": "      - uses: go-semantic-release/action@v1\n"},
			want:      true,
		},
		{
			name:      "a job uses the shared workflow",
			workflows: map[string]string{"release.yml": "    uses: datapointchris/reusable-workflows/.github/workflows/go-semantic-release.yml@v1\n"},
			want:      true,
		},
		{
			// A repo tagging a nested CLI with svu explains in a comment why it
			// does not use the analyzer, and that cannot cut a major.
			name:      "a comment names it",
			workflows: map[string]string{"release.yml": "# not go-semantic-release: it hardcodes the v tag prefix\n      - run: svu next --v0\n"},
			want:      false,
		},
		{
			name:      "a different releaser",
			workflows: map[string]string{"release.yml": "      - uses: python-semantic-release/python-semantic-release@v10\n"},
			want:      false,
		},
		{
			name:       "a workflow it cannot read",
			workflows:  map[string]string{"validate.yml": "jobs: {}\n"},
			unreadable: "release.yml",
			want:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, workflowsDir)
			if tc.workflows != nil {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			}
			for name, body := range tc.workflows {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			// A dangling symlink fails the read whatever user runs the test.
			if tc.unreadable != "" {
				if err := os.Symlink(filepath.Join(root, "absent"), filepath.Join(dir, tc.unreadable)); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
			if got := InvokesGoSemanticRelease(root); got != tc.want {
				t.Errorf("InvokesGoSemanticRelease = %v, want %v", got, tc.want)
			}
		})
	}
}

// A root component is the common case and should not carry a redundant
// working-directory or a directory suffix in its job name.
func TestGenerateOmitsWorkingDirectoryAtRoot(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", keepWhole(comps("go", "."), nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if !strings.Contains(workflow, "  go:") {
		t.Errorf("root component should produce a bare job name:\n%s", workflow)
	}
	// Match the defaults key, not the word — block comments mention it too.
	if strings.Contains(workflow, "        working-directory:") {
		t.Error("root component should not set a defaults working-directory")
	}
}

// Restoring setup-go's cache over a module cache that already holds its files
// fails per file, so a job restores at most once, and only on a runner that
// starts empty. A self-hosted runner keeps GOMODCACHE between jobs. A hosted
// job setting Go up for two modules would otherwise restore over itself.
func TestAJobRestoresTheGoCacheOnceAndOnlyOnARunnerThatStartsEmpty(t *testing.T) {
	type setupGo struct {
		Cache          bool   `yaml:"cache"`
		DependencyPath string `yaml:"cache-dependency-path"`
	}
	type workflowFile struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string  `yaml:"uses"`
				With setupGo `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	components := comps("go", "api", "go", "cli")
	for _, testCase := range []struct {
		runner Runner
		want   map[string][]setupGo
	}{
		{hostedRunner(t), map[string][]setupGo{
			"go-api": {{true, "api/go.sum"}},
			"go-cli": {{true, "cli/go.sum"}},
			HooksJob: {{true, "api/go.sum\ncli/go.sum\n"}, {false, "cli/go.sum"}},
		}},
		{SelfHosted, map[string][]setupGo{
			"go-api": {{false, "api/go.sum"}},
			"go-cli": {{false, "cli/go.sum"}},
			HooksJob: {{false, "api/go.sum"}, {false, "cli/go.sum"}},
		}},
	} {
		workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, owedConfig(t, components), keepWhole(components, nil), Ungated, nil, Everywhere(testCase.runner), DockerChecks{})
		if err != nil {
			t.Fatalf("Generate(%s): %v", testCase.runner, err)
		}
		var parsed workflowFile
		if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
			t.Fatalf("runner %s: the workflow is not YAML: %v\n%s", testCase.runner, err, workflow)
		}
		for job, want := range testCase.want {
			var got []setupGo
			for _, step := range parsed.Jobs[job].Steps {
				if strings.HasPrefix(step.Uses, "actions/setup-go@") {
					got = append(got, step.With)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("runner %s, job %s: setup-go caches %+v, want %+v", testCase.runner, job, got, want)
			}
		}
	}
}

func TestGenerateFailsWhenNoComponentHasABlock(t *testing.T) {
	if _, err := Generate(os.DirFS("blocks"), testManifest(t), comps("docker", "."), "", nil, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{}); err == nil {
		t.Fatal("expected an error rather than a workflow with zero jobs")
	}
}

// The declaration, not the block file, decides each action's version, and the
// caller names the shared workflow at the exact release and commit it pins.
// The stamp written beside it is what a rollout reads.
func TestGenerateTakesActionVersionsFromManifest(t *testing.T) {
	manifest := testManifest(t)
	manifest.Version = 42
	sha := strings.Repeat("9", 40)
	for i := range manifest.Actions {
		switch manifest.Actions[i].Uses {
		case "actions/checkout":
			manifest.Actions[i].Version = "v99"
		case SharedValidateUses:
			manifest.Actions[i].Version, manifest.Actions[i].Sha = "v9.9.9", sha
		}
	}

	components := comps("go", ".")
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, "", keepWhole(components, nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if !strings.Contains(workflow, "actions/checkout@v99") {
		t.Errorf("manifest action version not applied:\n%s", workflow)
	}
	if want := "    uses: " + SharedValidateUses + "@" + sha + " # v9.9.9\n"; !strings.Contains(workflow, want) {
		t.Errorf("the validate job does not call the declared release of the shared workflow, want %q:\n%s", want, workflow)
	}
	if !strings.HasPrefix(workflow, "# forge-toolchain: 42") {
		t.Errorf("stamp missing or wrong: %q", strings.SplitN(workflow, "\n", 2)[0])
	}

	manifest.Actions = slices.DeleteFunc(manifest.Actions, func(action toolchain.Action) bool { return action.Uses == SharedValidateUses })
	if _, err := Generate(os.DirFS("blocks"), manifest, components, "", nil, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{}); err == nil || !strings.Contains(err.Error(), SharedValidateUses) {
		t.Errorf("Generate with no release of the shared workflow declared = %v, want a refusal naming it", err)
	}
}

// A library deployed to an older Python is tested on its own floor, and the
// rest of the workflow on the highest, whether the shared workflow runs its
// jobs or the caller keeps them.
func TestGeneratePinsEachPythonJobToItsFloor(t *testing.T) {
	floors := map[string]string{"library": "3.11", "cli": "3.13"}
	components := comps("python", "library", "python", "cli")
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", nil, Ungated, floors, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got, want := inputOf(workflow, "components"), `'{"python":[{"dir":"library","uv-python":"3.11"},{"dir":"cli"}]}'`; got != want {
		t.Errorf("components input = %s, want %s", got, want)
	}
	if got := inputOf(workflow, "uv-python"); got != `"3.13"` {
		t.Errorf("uv-python input = %s, want the highest floor", got)
	}

	kept, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", keepWhole(components, nil), Ungated, floors, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(kept, "\nenv:\n  UV_PYTHON: \"3.13\"\n") {
		t.Errorf("workflow UV_PYTHON is not the highest floor:\n%s", kept)
	}
	for _, job := range []string{"python-library", "python-library-floors"} {
		if steps := jobSteps(kept, job); !strings.Contains(steps, "    env:\n      UV_PYTHON: \"3.11\"\n") {
			t.Errorf("the %s job does not run on the library's floor:\n%s", job, steps)
		}
	}
	if strings.Count(kept, "UV_PYTHON") != 3 {
		t.Errorf("want UV_PYTHON on the workflow and the library's two jobs only:\n%s", kept)
	}
}

// A dependency floor no job installs can sit below an import for months while
// the locked tests pass. Each python component gets a floors job, and the
// setup its python job's before: section does, such as a token for private
// dependencies, runs there too.
func TestEachPythonComponentIsTestedAtItsDependencyFloors(t *testing.T) {
	components := comps("python", "library", "python", "cli")
	custom := keepWhole(components, map[string]string{
		"before:python-cli": "      # > custom:before:python-cli - Java 17\n" +
			"      - run: echo java",
	})
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", custom, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, dir := range []string{"library", "cli"} {
		header := jobSteps(workflow, "python-"+dir+"-floors")
		if !strings.Contains(header, "    name: \"Python tests at each dependency's declared floor in "+dir+"\"\n") ||
			!strings.Contains(header, "        working-directory: "+dir+"\n") {
			t.Errorf("no floors job for %s:\n%s", dir, header)
		}
		if steps := jobSteps(workflow, "python-"+dir+"-floors"); !strings.Contains(steps, "uv sync --resolution lowest-direct --all-extras --no-default-groups\n") {
			t.Errorf("the %s floors job does not install the floors:\n%s", dir, steps)
		}
	}
	if steps := jobSteps(workflow, "python-cli-floors"); !strings.Contains(steps, "      # repeated from custom:before:python-cli - Java 17\n      - run: echo java\n") {
		t.Errorf("the cli floors job does not run the cli job's before: section:\n%s", steps)
	}

	delete(custom, "before:"+HooksJob)
	extracted := precommit.ExtractCustomSections(workflow)
	if !maps.Equal(extracted, custom) {
		t.Errorf("extracted sections = %v, want only the original %v", extracted, custom)
	}
}

func TestGenerateUsesAThirdPartyActionByItsCommit(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", "."), "", keepWhole(comps("python", "."), nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if want := "uses: astral-sh/setup-uv@" + strings.Repeat("a", 40) + " # v0.0.1\n"; !strings.Contains(workflow, want) {
		t.Errorf("setup-uv not used by its declared commit:\n%s", workflow)
	}
}

// A commit fixes setup-uv's and setup-terraform's code, and each still
// installs whatever its tool released last unless an input names the release.
func TestEveryJobInstallsTheDeclaredUvAndTerraform(t *testing.T) {
	workflow := generateFor(t, comps("python", ".", "terraform", "infra"))
	for job, want := range map[string]string{
		"python":          `version: "0.0.0-fixture-uv-pre-commit"`,
		HooksJob:          `version: "0.0.0-fixture-uv-pre-commit"`,
		"terraform-infra": `terraform_version: "fixture-terraform"`,
	} {
		if !strings.Contains(jobSteps(workflow, job), want) {
			t.Errorf("the %s job does not install the declared release (%s):\n%s", job, want, jobSteps(workflow, job))
		}
	}
	if !strings.Contains(jobSteps(workflow, HooksJob), `terraform_version: "fixture-terraform"`) {
		t.Errorf("the hooks job's terraform is not the declared release:\n%s", jobSteps(workflow, HooksJob))
	}
}

// Terraform's validate refuses OpenTofu's encryption block, so a component
// declaring terraform_cli as tofu runs its hooks, init and test on tofu, which
// both jobs install. tflint and terraform-docs parse the block and stay put.
func TestATofuComponentRunsItsHooksAndTestsOnOpenTofu(t *testing.T) {
	components := []config.Component{{Stack: "terraform", Dir: "terraform/router", TerraformCLI: config.OpenTofu}}

	hooks := owedConfig(t, components)
	wantHooks := "    hooks:\n" +
		"      - id: terraform_validate\n" +
		"        args: [--hook-config=--tf-path=tofu]\n" +
		"      - id: terraform_fmt\n" +
		"        args: [--hook-config=--tf-path=tofu]\n"
	if !strings.Contains(hooks, wantHooks) || strings.Count(hooks, "--tf-path") != 2 {
		t.Errorf("want --tf-path=tofu on the two pre-commit-terraform hooks alone:\n%s", hooks)
	}

	workflow := generateFor(t, components)
	wantSetup := "      - name: Install OpenTofu\n" +
		"        uses: opentofu/setup-opentofu@" + strings.Repeat("c", 40) + " # v0.0.3\n" +
		"        with:\n" +
		"          tofu_version: \"fixture-tofu\"\n" +
		"          tofu_wrapper: false\n"
	for _, job := range []string{"terraform-terraform-router", HooksJob} {
		if steps := jobSteps(workflow, job); !strings.Contains(steps, wantSetup) || strings.Contains(steps, "setup-terraform") {
			t.Errorf("the %s job does not install the declared OpenTofu in place of Terraform:\n%s", job, steps)
		}
	}
	if steps := jobSteps(workflow, "terraform-terraform-router"); !strings.Contains(steps, "run: tofu init -backend=false\n") || !strings.Contains(steps, "run: tofu test\n") {
		t.Errorf("the terraform job does not init and test with tofu:\n%s", steps)
	}
}

// A block's pin the versions file cannot fill would reach the runner as a
// literal `{{pin}}` and fail at dispatch, so generation refuses it instead.
func TestGenerateRefusesAPinTheManifestCannotFill(t *testing.T) {
	manifest := testManifest(t)
	manifest.Tools = nil

	_, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", keepWhole(comps("go", "."), nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err == nil || !strings.Contains(err.Error(), "govulncheck") {
		t.Fatalf("Generate = %v, want a refusal naming govulncheck", err)
	}
}

// A before:<stack> section runs before the stack's steps, not before checkout.
// A repo can decrypt test secrets out of secrets/ in one, which needs the
// workspace to exist.
func TestCustomBeforeSectionFollowsCheckout(t *testing.T) {
	custom := map[string]string{
		"before:python": "      # > custom:before:python - Secrets\n" +
			"      - run: sops decrypt secrets/test.enc.env > .env",
	}

	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", "."), "", custom, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	checkout := strings.Index(workflow, "actions/checkout")
	section := strings.Index(workflow, "custom:before:python")
	generated := strings.Index(workflow, "# generated:python")
	if checkout < 0 || section < 0 || generated < 0 {
		t.Fatalf("missing a landmark in:\n%s", workflow)
	}
	if checkout >= section || section >= generated {
		t.Error("before: section must sit between checkout and the generated block")
	}
}

// An after:<stack> section on any job but the last one is where the extractor's
// terminator is load-bearing.
//
// The # generated: marker sits inside the job, below the checkout, so a section
// reaching for the next marker alone would take the following job's key and
// steps as its own content. Regeneration writes both back and the workflow
// carries the key twice — which jactionlint catches, but only in what
// regeneration produces, so the file on disk stays green and the fault lands on
// whoever syncs next.
func TestAnAfterSectionStopsAtTheNextJob(t *testing.T) {
	custom := map[string]string{
		"after:python": "      # > custom:after:python - extra\n" +
			"      - run: echo extra",
	}

	first, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", ".", "go", "api"), "", keepWhole(comps("python", ".", "go", "api"), custom), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	extracted := precommit.ExtractCustomSections(first)
	if strings.Contains(extracted["after:python"], "go-api:") {
		t.Errorf("after:python swallowed the next job:\n%s", extracted["after:python"])
	}

	second, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", ".", "go", "api"), "", extracted, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if second != first {
		t.Error("regenerating from the extracted sections must be a no-op")
	}
	if count := strings.Count(second, "\n  go-api:\n"); count != 1 {
		t.Errorf("go-api job key appears %d times, want 1:\n%s", count, second)
	}
}

// after:all is the section a job key does not terminate. It is appended below
// the last job rather than among a job's steps, so a whole hand-written job is
// its content — a repo whose deploy suite lives in one carries it that way. Its
// jobs gain the guard and the need on the caller's already-passed job once,
// joined to their own condition and needs, and a regeneration leaves them as
// they are. A guard that forge wrote before is replaced, not joined, whether
// it carries the marker or not, and whatever its terms said.
func TestAnAfterAllSectionKeepsItsWholeJobAndGainsTheGuardOnce(t *testing.T) {
	runner := string(hostedRunner(t))
	job := func(name string, header ...string) string {
		return "  " + name + ":\n" + strings.Join(header, "") + "    runs-on: " + runner + "\n    steps:\n      - run: " + name
	}
	marker := "    " + guardMarker + "\n"
	notPassed := "(" + DraftGuard + ") && needs." + AlreadyPassedJob + ".outputs.passed != 'true'"
	section := func(pyinfra, site, deploy, report []string) string {
		return "# > custom:after:all - the deploy suite\n" + strings.Join([]string{
			job("pyinfra", pyinfra...), job("site", site...), job("deploy", deploy...), job("report", report...),
		}, "\n")
	}
	custom := section(nil,
		[]string{"    if: github.event_name == 'pull_request'  # previews only\n"},
		[]string{"    needs: pyinfra  # after the suite\n"},
		[]string{"    if: always()\n", "    needs:\n", "      - pyinfra\n"})
	guarded := section(
		[]string{marker, "    if: ${{ !" + canceledCheck + " && " + notPassed + " }}\n", "    needs: " + AlreadyPassedJob + "\n"},
		[]string{marker, "    if: ${{ !" + canceledCheck + " && " + notPassed + " && (github.event_name == 'pull_request') }} # previews only\n", "    needs: " + AlreadyPassedJob + "\n"},
		[]string{marker, "    if: ${{ !" + canceledCheck + " && " + notPassed + " && needs.pyinfra.result == 'success' }}\n", "    needs: [pyinfra, " + AlreadyPassedJob + "] # after the suite\n"},
		[]string{marker, "    if: ${{ " + notPassed + " && (always()) }}\n", "    needs:\n", "      - pyinfra\n", "      - " + AlreadyPassedJob + "\n"})
	unmarked := unmarkedGuards[0]
	drafted := section(
		[]string{"    if: " + unmarked + "\n"},
		[]string{"    if: ${{ (" + unmarked + ") && (github.event_name == 'pull_request') }} # previews only\n"},
		[]string{"    if: " + unmarked + "\n", "    needs: pyinfra  # after the suite\n"},
		[]string{"    if: ${{ (" + unmarked + ") && (always()) }}\n", "    needs:\n", "      - pyinfra\n"})
	respelled := strings.ReplaceAll(guarded, "("+DraftGuard+")", "(github.event_name != 'pull_request' || github.event.pull_request.draft == false)")

	generate := func(sections map[string]string) string {
		workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", sections, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		return workflow
	}
	first := generate(map[string]string{"after:all": custom})
	if got := precommit.ExtractCustomSections(first)["after:all"]; got != guarded {
		t.Errorf("after:all =\n%s\nwant\n%s", got, guarded)
	}
	if second := generate(precommit.ExtractCustomSections(first)); second != first {
		t.Error("regenerating from the guarded section must be a no-op")
	}
	if got := guardCustomJobs(drafted); got != guarded {
		t.Errorf("the draft guard forge wrote before stays beside the current one:\n%s", got)
	}
	if got := guardCustomJobs(respelled); got != guarded {
		t.Errorf("a marked guard whose terms changed stays beside the current one:\n%s", got)
	}
}

var lastQuotedArgument = regexp.MustCompile(`"([^"]*)"\s*$`)

type clone struct {
	destination string
	line        int
}

// clones finds each `git clone` in a block and the path it writes to. A clone
// spans backslash continuation lines, and its destination is the last quoted
// argument of the last of them.
func clones(block string) []clone {
	lines := strings.Split(block, "\n")

	var found []clone
	for i, line := range lines {
		if !strings.Contains(line, "git clone") {
			continue
		}
		last := i
		for last+1 < len(lines) && strings.HasSuffix(strings.TrimSpace(lines[last]), `\`) {
			last++
		}
		if m := lastQuotedArgument.FindStringSubmatch(strings.TrimSpace(lines[last])); m != nil {
			found = append(found, clone{destination: m[1], line: i})
		}
	}
	return found
}

// madeByMktemp matches a shell variable assigned a directory `mktemp -d` makes.
var madeByMktemp = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)=\$\(mktemp -d\b`)

// A self-hosted runner keeps $HOME between jobs and shares it with every other
// repo's runner on the box. A bare clone into it succeeds there exactly once
// and exits 128 on every job after — "already exists and is not an empty
// directory". Clearing the path first fails differently: two jobs at once
// delete and clone over each other, and one exits 128 with "could not open
// .../tmp_pack_..." mid-fetch. A directory `mktemp -d` just made is the one
// target no other job can be writing. $RUNNER_TEMP is wiped per job and needs
// neither.
func TestEveryCloneIntoAPathThatOutlivesTheJobLandsInADirectoryMadeForIt(t *testing.T) {
	entries, err := os.ReadDir("blocks")
	if err != nil {
		t.Fatalf("ReadDir(blocks): %v", err)
	}

	persistent := 0
	for _, entry := range entries {
		body, err := os.ReadFile(filepath.Join("blocks", entry.Name()))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", entry.Name(), err)
		}
		lines := strings.Split(string(body), "\n")

		for _, c := range clones(string(body)) {
			if strings.Contains(c.destination, "$RUNNER_TEMP") {
				continue
			}
			persistent++

			made := false
			for _, before := range lines[:c.line] {
				if m := madeByMktemp.FindStringSubmatch(before); len(m) > 1 && "$"+m[1] == c.destination {
					made = true
					break
				}
			}
			if !made {
				t.Errorf("%s: clone into %s is not into a directory mktemp -d made for it, so on a self-hosted runner it meets what another job left or is writing",
					entry.Name(), c.destination)
			}
		}
	}

	if persistent == 0 {
		t.Fatal("no clone outside $RUNNER_TEMP found; the hooks block's bats setup clones its helpers under $HOME")
	}
}

// The ci die refuses a vue repo missing NodeVersionFile. A block reading any
// other file would pass that check and fail at setup-node.
func TestTheVueJobTakesNodeFromTheFileTheDieRequires(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("vue", "web"), "", keepWhole(comps("vue", "web"), nil), Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(workflow, "node-version-file: "+NodeVersionFile+"\n") {
		t.Errorf("the vue job does not read %s:\n%s", NodeVersionFile, workflow)
	}
	if strings.Contains(workflow, "node-version:") {
		t.Errorf("the vue job carries a Node version of its own:\n%s", workflow)
	}
}

// Regeneration carries a custom section across as written, so one naming a
// declared action would keep its old version through every bump.
func TestACustomSectionTakesTheDeclaredPins(t *testing.T) {
	custom := map[string]string{
		"after:go": "      # > custom:after:go - release check\n" +
			"      - uses: actions/checkout@v1",
	}

	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", custom, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(workflow, "actions/checkout@v1") {
		t.Errorf("the custom section kept its own pin:\n%s", workflow)
	}
}

// Every stack a component can declare renders a caller beside a Go component
// that holds a before: step, with an after: step on the stack's own job. The
// validate job calls the declared release and is passed every stack, because
// only the Go job stays whole in the caller. The after: step runs in a job of
// its own beside validate, behind the caller's already-passed job, as the
// after:all job does. The hooks job
// goes to the call wherever another Go component lets the shared hooks job set
// Go up. On a self-hosted runner the kept Go job opens with the main scope's
// restores, through the repository variable and at the release validate calls.
// Regenerating from the sections the caller holds writes it again unchanged.
// With every input in use and no section, the caller passes only inputs and
// stacks the shared workflow at this commit takes, so a release cut from it
// runs the caller.
func TestEveryStackRendersACallerThatKeepsEachCustomJob(t *testing.T) {
	manifest := testManifest(t)
	ref, err := sharedValidateRef(manifest)
	if err != nil {
		t.Fatal(err)
	}
	uses, _, _ := strings.Cut(ref, " #")
	restore := "uses: " + SharedWorkflowsRepo + "/" + cacheRestoreAction + strings.TrimPrefix(ref, SharedValidateUses)
	_, withJobs, _, err := stackBlocks(os.DirFS("blocks"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := GenerateSharedValidate(os.DirFS("blocks"), manifest)
	if err != nil {
		t.Fatal(err)
	}
	withDocker, err := RunnersFor(true, []string{DockerLabel}, manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, stack := range config.Stacks {
		t.Run(stack, func(t *testing.T) {
			components := comps(stack, "app", "go", ".")
			if stack == config.StackTerraform {
				components[0].TerraformCLI = config.OpenTofu
			}
			stackJob := JobName(components[0])
			custom := map[string]string{
				"before:go":         "      # > custom:before:go - a database\n      - run: echo database",
				"after:" + stackJob: "      # > custom:after:" + stackJob + " - generated code is current\n      - run: echo drift",
				"after:hooks":       "      # > custom:after:hooks - the lines the change adds\n      - run: git diff \"$BASE\" HEAD",
				"after:all":         "# > custom:after:all - end to end\n  e2e:\n    needs: already-passed\n    runs-on: ubuntu-26.04\n    steps:\n      - run: echo e2e",
			}
			hooks := owedConfig(t, components)
			workflow, err := Generate(os.DirFS("blocks"), manifest, components, hooks, custom, Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			var parsed struct {
				Jobs map[string]struct {
					Name  string    `yaml:"name"`
					Uses  string    `yaml:"uses"`
					Needs needsList `yaml:"needs"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
				t.Fatalf("the caller does not parse: %v\n%s", err, workflow)
			}
			if got := parsed.Jobs[ValidateJob].Uses; got != uses {
				t.Errorf("validate calls %q, want %q", got, uses)
			}
			category := precommit.StackToCategory(stack)
			hasJob := slices.Contains(withJobs, category)
			hooksLeave := category == config.StackGo
			for job, want := range map[string]bool{"go": true, "e2e": true, AlreadyPassedJob: true, stackJob: false, AfterJobName(stackJob): hasJob, HooksJob: !hooksLeave, AfterJobName(HooksJob): hooksLeave} {
				if _, ok := parsed.Jobs[job]; ok != want {
					t.Errorf("the caller holds a %s job: %v, want %v\n%s", job, ok, want, workflow)
				}
			}
			// The section reads the base commit that the hooks job's scope step
			// fetched, so its own job runs every step ahead of the hooks.
			hooksSection := "      # > custom:after:hooks - the lines the change adds"
			if hooksLeave {
				steps := jobSteps(workflow, AfterJobName(HooksJob))
				scope, section := strings.Index(steps, "id: hook-scope"), strings.Index(steps, hooksSection)
				if scope < 0 || section < scope || strings.Contains(steps, `run: bash "$RUNNER_TEMP/run-hook"`) {
					t.Errorf("the %s job does not run the hooks job's steps ahead of the hooks, then the section:\n%s", AfterJobName(HooksJob), steps)
				}
			} else if !strings.Contains(jobSteps(workflow, HooksJob), hooksSection) {
				t.Errorf("the kept hooks job does not run its after: section:\n%s", jobSteps(workflow, HooksJob))
			}
			for _, job := range []string{"e2e", AfterJobName(stackJob), AfterJobName(HooksJob)} {
				if got, ok := parsed.Jobs[job]; ok && !slices.Equal(got.Needs, []string{AlreadyPassedJob}) {
					t.Errorf("the %s job needs %v, want only %s", job, got.Needs, AlreadyPassedJob)
				}
			}
			if hasJob {
				if got := parsed.Jobs[AfterJobName(stackJob)].Name; got != "generated code is current" {
					t.Errorf("the after: section's job is named %q, want its marker's description", got)
				}
				if steps := jobSteps(workflow, AfterJobName(stackJob)); !strings.Contains(steps, "      # > custom:after:"+stackJob+" - generated code is current\n      - run: echo drift") {
					t.Errorf("the %s job does not run the section:\n%s", AfterJobName(stackJob), steps)
				}
			}
			if passed := strings.Contains(inputOf(workflow, "stacks"), `"`+category+`"`); hasJob && !passed {
				t.Errorf("stacks input %s does not pass %s", inputOf(workflow, "stacks"), category)
			}
			if passed := inputOf(workflow, "hooks") != ""; passed != hooksLeave {
				t.Errorf("hooks input %q is passed: %v, want %v", inputOf(workflow, "hooks"), passed, hooksLeave)
			}
			again, err := Generate(os.DirFS("blocks"), manifest, components, hooks, precommit.ExtractCustomSections(workflow), Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
			if err != nil || again != workflow {
				t.Errorf("regenerating from the sections the caller holds changed it: %v\n%s", err, again)
			}

			private, err := Generate(os.DirFS("blocks"), manifest, components, hooks, custom, Gated, nil, withDocker, DockerChecks{})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			kept := jobSteps(private, "go")
			restores, before := strings.Index(kept, restore), strings.Index(kept, "# > custom:before:go")
			if restores < 0 || before < restores || !strings.Contains(kept, "if: ${{ vars."+CacheRegistryVariable+" != '' }}") ||
				!strings.Contains(kept, "registry: ${{ vars."+CacheRegistryVariable+" }}") {
				t.Errorf("the kept go job does not open with the main scope's restores through vars.%s at %q:\n%s", CacheRegistryVariable, restore, kept)
			}
			// The archives the kept jobs restore are filled by the main-caches
			// call, so it is passed the kept Go component and every hook.
			var fill struct {
				Jobs map[string]struct {
					With map[string]any `yaml:"with"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal([]byte(private), &fill); err != nil {
				t.Fatal(err)
			}
			with := fill.Jobs[MainCachesJob].With
			var warmed map[string][]sharedComponent
			if components, _ := with["components"].(string); json.Unmarshal([]byte(components), &warmed) != nil ||
				!slices.ContainsFunc(warmed[config.StackGo], func(c sharedComponent) bool { return c.Dir == "." }) || with["hooks"] == nil {
				t.Errorf("the %s call is not passed the kept go component and the hooks: %v\n%s", MainCachesJob, with, private)
			}

			thin, err := Generate(os.DirFS("blocks"), manifest, components, hooks, nil, Gated, map[string]string{"app": "3.12"}, withDocker, DockerChecks{})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if lacks, err := ReleaseLacks(thin, shared); err != nil || len(lacks) > 0 {
				t.Errorf("the shared workflow does not take %v (%v) from the caller:\n%s", lacks, err, thin)
			}
		})
	}
}

// A repo's stack smoke and the images its release builds reach the validate
// call, and the shared jobs read each fact as the registry declared it, on a
// private repo's Docker seats. life's compose files read tests/testing.env,
// so its env files reach Compose in order. A stack smoke naming no compose file is
// refused.
func TestTheStackSmokeAndTheImageBuildsReachTheSharedJobs(t *testing.T) {
	manifest := testManifest(t)
	runners, err := RunnersFor(true, nil, manifest)
	if err != nil {
		t.Fatal(err)
	}
	command := `curl -fsS 'http://localhost:8080/' && echo "the stack answers"`
	docker := DockerChecks{
		StackSmoke: &config.StackSmoke{
			ComposeFile: "docker-compose.dev.yml", EnvFiles: []string{"tests/testing.env", "tests/local.env"},
			Command: command, Playwright: "web",
		},
		ImageBuilds: []ImageBuild{
			{Image: "ghcr.io/owner/app", BuildArgs: []string{"APP_VERSION=0.0.0", "MODE=ci"}},
			{
				Image: "ghcr.io/owner/app-web", Context: "web", File: "web/Dockerfile", Target: "production",
				Platforms: "linux/amd64,linux/arm64", CacheRef: "ghcr.io/owner/app-web:cache",
			},
		},
	}
	caller, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", nil, Ungated, nil, runners, docker)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var calls struct {
		Jobs map[string]struct {
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(caller), &calls); err != nil {
		t.Fatalf("the caller does not parse: %v\n%s", err, caller)
	}
	shared := sharedWorkflow(t)
	if lacks, err := ReleaseLacks(caller, shared); err != nil || len(lacks) > 0 {
		t.Errorf("the shared workflow does not take %v (%v) from the caller:\n%s", lacks, err, caller)
	}

	var jobs struct {
		Jobs map[string]struct {
			RunsOn   string            `yaml:"runs-on"`
			Env      map[string]string `yaml:"env"`
			With     map[string]string `yaml:"with"`
			Strategy struct {
				Matrix struct {
					Image string `yaml:"image"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(shared), &jobs); err != nil {
		t.Fatalf("the shared workflow does not parse: %v", err)
	}
	ctx := map[string]any{"inputs": calls.Jobs[ValidateJob].With}
	dockerSeats := []any{"self-hosted", RunnerLabel, DockerLabel}
	smoke := jobs.Jobs[StackSmokeJob]
	if got := evaluate(t, bareExpression(smoke.RunsOn), ctx); !slices.Equal(got.([]any), dockerSeats) {
		t.Errorf("the stack smoke runs on %v, want %v", got, dockerSeats)
	}
	for name, want := range map[string]string{
		"COMPOSE_FILE": "docker-compose.dev.yml", "COMPOSE_ENV_FILES": "tests/testing.env,tests/local.env",
		"SMOKE_COMMAND": command, "PLAYWRIGHT_DIR": "web",
	} {
		if got := interpolate(t, smoke.Env[name], ctx); got != want {
			t.Errorf("the stack smoke's %s is %q, want %q", name, got, want)
		}
	}

	build := jobs.Jobs[ImageBuildJob]
	entries, _ := evaluate(t, bareExpression(build.Strategy.Matrix.Image), ctx).([]any)
	want := []map[string]string{
		{
			"image": "ghcr.io/owner/app", "context": ".", "file": "", "target": "", "platforms": "linux/amd64",
			"cache-ref": "", "build-args": "APP_VERSION=0.0.0\nMODE=ci",
		},
		{
			"image": "ghcr.io/owner/app-web", "context": "web", "file": "web/Dockerfile", "target": "production",
			"platforms": "linux/amd64,linux/arm64", "cache-ref": "ghcr.io/owner/app-web:cache", "build-args": "",
		},
	}
	if len(entries) != len(want) {
		t.Fatalf("the image build's matrix holds %d entries, want %d", len(entries), len(want))
	}
	for i, entry := range entries {
		matrix := map[string]any{"inputs": ctx["inputs"], "matrix": map[string]any{"image": entry}}
		if got := interpolate(t, build.With["runs-on"], matrix); got != `["self-hosted","private-ci","docker"]` {
			t.Errorf("image %d builds on %s, want the Docker seats", i, got)
		}
		for input, value := range want[i] {
			if got := interpolate(t, build.With[input], matrix); got != value {
				t.Errorf("image %d passes image-build.yml %s %q, want %q", i, input, got, value)
			}
		}
	}

	hosted, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", nil, Ungated, nil, Everywhere(hostedRunner(t)), docker)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := inputOf(hosted, DockerRunsOnInput); got != "" {
		t.Errorf("a public repo passes %s %s, where the hosted image runs Docker", DockerRunsOnInput, got)
	}
	if _, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", nil, Ungated, nil, runners,
		DockerChecks{StackSmoke: &config.StackSmoke{Command: command}}); err == nil {
		t.Error("Generate took a stack smoke naming no compose file")
	}
}
