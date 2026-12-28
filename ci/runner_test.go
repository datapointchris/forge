package ci

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
)

// runsOnLines returns every runs-on value in a generated workflow.
//
// Every job, not the first: the emission site is inside the per-component loop,
// so a change that reads visibility once outside it would still produce a
// correct-looking first job.
func runsOnLines(workflow string) []string {
	var values []string
	for _, line := range strings.Split(workflow, "\n") {
		if value, ok := strings.CutPrefix(line, "    runs-on: "); ok {
			values = append(values, value)
		}
	}
	return values
}

func TestAPrivateRepoTakesTheSelfHostedPoolOnEveryJob(t *testing.T) {
	components := comps("go", "api", "go", "cli", "vue", "web")
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), components, "", keepWhole(components, nil), Ungated, nil, Everywhere(SelfHosted), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	values := runsOnLines(workflow)
	if len(values) != 6 {
		t.Fatalf("runs-on lines = %v, want one per job and one per cancel job", values)
	}
	for _, value := range values {
		if value != string(SelfHosted) {
			t.Errorf("runs-on = %q, want %q", value, SelfHosted)
		}
	}
}

// The security property the whole visibility split exists for. A fork's pull
// request on a public repo runs the fork's own code on whatever runner it lands
// on, and a self-hosted runner sits inside a private network.
//
// The label is searched for across the whole workflow rather than on the
// runs-on lines alone, because a block that named it in a step would reach the
// runner just as well.
func TestAPublicRepoNeverNamesTheSelfHostedPool(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "api", "go", "cli", "vue", "web"), "", nil, Ungated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if strings.Contains(workflow, RunnerLabel) {
		t.Errorf("a public repo's workflow names %q:\n%s", RunnerLabel, workflow)
	}
	if got := inputOf(workflow, CacheRegistryInput); got != "" {
		t.Errorf("a public repo's caller names a cache registry, which no hosted runner reaches: %s", got)
	}
}

// A public repo's hand-written workflow can ask for the pool in any runs-on
// shape, and jactionlint 2 accepts each one. The die reports what this names.
func TestAHandWrittenJobAskingForASelfHostedRunnerIsNamedInEveryRunsOnShape(t *testing.T) {
	workflow := `
jobs:
  label:
    runs-on: self-hosted
  list:
    runs-on: [self-hosted, linux]
  group:
    runs-on:
      group: anything
      labels: [ci-fleet]
  hosted:
    runs-on: ubuntu-26.04
  matrix:
    runs-on: ${{ matrix.os }}
`
	if got, want := SelfHostedJobs(workflow), []string{"group", "label", "list"}; !slices.Equal(got, want) {
		t.Errorf("SelfHostedJobs = %v, want %v", got, want)
	}
}

// A label that would leave every job queued is refused: one no self-hosted
// runner carries, or any label on a repo that takes the hosted image.
func TestARunnerLabelThatNoRunnerCanTakeIsRefused(t *testing.T) {
	manifest := testManifest(t)
	for _, refused := range []struct {
		private bool
		labels  []string
	}{
		{true, []string{"dockr"}},
		{false, []string{DockerLabel}},
	} {
		if runner, err := RunnerFor(refused.private, refused.labels, manifest); err == nil {
			t.Errorf("RunnerFor(%v, %v) = %q, want a refusal", refused.private, refused.labels, runner)
		}
	}
}

func TestAPublicRepoRunsOnTheImageTheDeclarationPins(t *testing.T) {
	manifest := testManifest(t)
	manifest.HostedRunner = "ubuntu-98.10"

	runner, err := RunnerFor(false, nil, manifest)
	if err != nil {
		t.Fatalf("RunnerFor: %v", err)
	}
	components := comps("go", "api", "vue", "web")
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, "", keepWhole(components, nil), Ungated, nil, Everywhere(runner), DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := inputOf(workflow, "runs-on"); got != `'["ubuntu-98.10"]'` {
		t.Errorf("runs-on input = %s, want the declared ubuntu-98.10", got)
	}

	values := runsOnLines(workflow)
	if len(values) == 0 {
		t.Fatal("the workflow names no runner at all")
	}
	for _, value := range values {
		if value != "ubuntu-98.10" {
			t.Errorf("runs-on = %q, want the declared ubuntu-98.10", value)
		}
	}
}

// The lint config has to be a document jactionlint reads, not merely a file
// containing the label.
//
// Both the workflow and the config render the label, so comparing the two
// strings compares a value with itself — changing the label leaves that
// comparison passing. What can actually diverge is the structure around the
// label: rename the self-hosted-runner key or reshape the nesting and the file
// still contains the right word while declaring nothing to jactionlint, which is
// silent until it fails the repo's hook on the next commit.
func TestTheLintConfigDeclaresTheLabelWhereActionlintReadsIt(t *testing.T) {
	manifest := testManifest(t)
	manifest.SelfHostedLabels = []string{"self-hosted", "release", "daemon-free"}
	for _, runner := range []Runner{Hosted(manifest), SelfHosted} {
		workflow, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", keepWhole(comps("go", "."), nil), Ungated, nil, Everywhere(runner), DockerChecks{})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}

		values := runsOnLines(workflow)
		if len(values) == 0 {
			t.Fatalf("%s: the workflow names no runner at all", runner)
		}
		labels := strings.Split(strings.Trim(values[0], "[]"), ", ")

		config := ActionlintConfig(manifest, runner)
		var parsed struct {
			SelfHostedRunner struct {
				Labels []string `yaml:"labels"`
			} `yaml:"self-hosted-runner"`
		}
		if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
			t.Fatalf("the lint config is not valid YAML: %v", err)
		}

		for _, label := range labels {
			if !slices.Contains(parsed.SelfHostedRunner.Labels, label) {
				t.Errorf("the workflow runs on %q and self-hosted-runner.labels is %v:\n%s",
					label, parsed.SelfHostedRunner.Labels, config)
			}
		}
		if runner.IsSelfHosted() && !slices.Contains(parsed.SelfHostedRunner.Labels, DockerLabel) {
			t.Errorf("a private repo's self-hosted-runner.labels is %v, without %q for a hand-written job starting a container",
				parsed.SelfHostedRunner.Labels, DockerLabel)
		}
		// A hand-written job asks for any label of the vocabulary, and the
		// vocabulary repeats self-hosted, which the list holds once.
		vocabulary := slices.Contains(parsed.SelfHostedRunner.Labels, "release") && slices.Contains(parsed.SelfHostedRunner.Labels, "daemon-free")
		if vocabulary != runner.IsSelfHosted() {
			t.Errorf("%s: self-hosted-runner.labels is %v; the vocabulary's labels belong on a private repo's list alone",
				runner, parsed.SelfHostedRunner.Labels)
		}
		if runner.IsSelfHosted() && strings.Count(config, "    - self-hosted\n") != 1 {
			t.Errorf("self-hosted is declared more than once:\n%s", config)
		}
	}
}

// Every production caller outside this package takes its runner from RunnersFor
// rather than naming SelfHosted itself.
//
// Before the runner was a parameter, runs-on was the literal ubuntu-latest and
// a public repo naming the pool was unreachable by construction. It is now a
// caller's promise and SelfHosted is exported, so the guarantee is worth only
// as much as every call site — and a new one hardcoding it fails nothing else
// here. Asserted against the tree rather than against the one caller that
// exists, because the caller that breaks this has not been written yet.
//
// Test files are exempt on purpose: the die's own lint test passes SelfHosted
// directly, to measure what jactionlint does with a workflow naming the pool.
// Comparing against SelfHosted is fine and the die does it twice; what no
// caller may do is hand Generate a runner it chose itself. So the check reads
// the argument rather than the token, which a grep cannot tell apart.
func TestNoProductionCallerOutsideThisPackageNamesTheSelfHostedRunner(t *testing.T) {
	var offenders []string

	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}

		// Names bound to a RunnersFor result, so the common shape of assigning it
		// to a local and passing that local is accepted. Anything else — a
		// constant, a field, a value from elsewhere — is a caller choosing the
		// runner itself, which is the thing being ruled out.
		derived := map[string]bool{}
		ast.Inspect(parsed, func(node ast.Node) bool {
			assign, ok := node.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, rhs := range assign.Rhs {
				call, ok := rhs.(*ast.CallExpr)
				if !ok || !isSelector(call.Fun, "ci", "RunnersFor") || i >= len(assign.Lhs) {
					continue
				}
				if ident, ok := assign.Lhs[i].(*ast.Ident); ok {
					derived[ident.Name] = true
				}
			}
			return true
		})

		// runners is Generate's eighth parameter.
		const runnersArg = 7
		ast.Inspect(parsed, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || !isSelector(call.Fun, "ci", "Generate") || len(call.Args) <= runnersArg {
				return true
			}
			runner := call.Args[runnersArg]
			switch arg := runner.(type) {
			case *ast.CallExpr:
				if isSelector(arg.Fun, "ci", "RunnersFor") {
					return true
				}
			case *ast.Ident:
				if derived[arg.Name] {
					return true
				}
			}
			offenders = append(offenders, fmt.Sprintf("%s:%d", path, fset.Position(runner.Pos()).Line))
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if len(offenders) > 0 {
		t.Errorf("these hand ci.Generate a runner not taken from ci.RunnersFor: %v", offenders)
	}
}

// isSelector reports whether an expression is the qualified name pkg.name.
func isSelector(expr ast.Expr, pkg, name string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

// The measured case. A provisioning suite lived in a custom section with its
// own runs-on, which the generator preserves verbatim and never rewrites. It
// stayed on the hosted image while the three generated jobs moved, and a
// refused job reports zero steps rather than a failure — so the run read green
// apart from one job nobody looks at.
func TestACustomSectionOnAnotherRunnerIsNamedWithItsJob(t *testing.T) {
	workflow := "jobs:\n\n  go:\n    runs-on: [self-hosted, private-ci]\n" +
		"    steps:\n      - run: go test ./...\n\n" +
		"# > custom:after:all - the deploy suite\n  pyinfra:\n    runs-on: ubuntu-latest\n" +
		"    steps:\n      - run: pytest\n\n" +
		"  image:\n    runs-on: [self-hosted, private-ci, docker]\n" +
		"    steps:\n      - run: docker build .\n"

	foreign := ForeignRunners(workflow, SelfHosted)
	if len(foreign) != 1 {
		t.Fatalf("foreign = %v, want just the hosted custom job; a pool job asking for docker reaches a runner", foreign)
	}
	if !strings.Contains(foreign[0], "pyinfra") || !strings.Contains(foreign[0], "ubuntu-latest") {
		t.Errorf("foreign = %q, want the job name and the runner it names", foreign[0])
	}
}

// The stamp is what answers "is this repo current", and a generated file
// without one reads as hand-written to every die that checks.
func TestTheLintConfigCarriesTheGeneratedStamp(t *testing.T) {
	manifest := testManifest(t)
	manifest.Version = 42
	config := ActionlintConfig(manifest, SelfHosted)
	if !strings.HasPrefix(config, "# forge-toolchain: 42\n") {
		t.Errorf("stamp missing or wrong: %q", strings.SplitN(config, "\n", 2)[0])
	}
}

// inputOf is the value of the validate job's input name, or "" where the
// caller passes none.
func inputOf(workflow, name string) string {
	for _, line := range strings.Split(workflow, "\n") {
		if value, ok := strings.CutPrefix(line, "      "+name+": "); ok {
			return value
		}
	}
	return ""
}

// Each job asks one trust and one pod from the label vocabulary. A job that
// starts no container asks daemon-free, so it never takes a Docker seat, and a
// repo keeping release sets asks release in place of private-ci on main. The
// stack smoke and the image builds start containers, so they ask Docker seats.
func TestEachJobAsksTheTrustAndPodItNeeds(t *testing.T) {
	manifest := testManifest(t)
	components := comps("go", ".", "go", "api")
	components[1].RunnerLabels = []string{DockerLabel}
	smoke := DockerChecks{StackSmoke: &config.StackSmoke{ComposeFile: "compose.yaml"}}
	generate := func(runners Runners) string {
		t.Helper()
		workflow, err := Generate(os.DirFS("blocks"), manifest, components, owedConfig(t, components), nil, Gated, nil, runners, smoke)
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		return workflow
	}
	runners, err := RunnersFor(true, nil, manifest)
	if err == nil {
		runners, err = runners.WithComponentLabels("app", components)
	}
	if err != nil {
		t.Fatalf("runners: %v", err)
	}

	workflow := generate(runners)
	if got, want := inputOf(workflow, "runs-on"), `'["self-hosted","private-ci","daemon-free"]'`; got != want {
		t.Errorf("runs-on = %s, want %s", got, want)
	}
	if got := inputOf(workflow, "hooks-runs-on"); got != "" {
		t.Errorf("hooks-runs-on = %s, want none beside a daemon-free runs-on", got)
	}
	if got, want := inputOf(workflow, CacheRegistryInput), "${{ vars."+CacheRegistryVariable+" }}"; got != want {
		t.Errorf("%s = %s, want %s", CacheRegistryInput, got, want)
	}
	if got, want := inputOf(workflow, "components"), `'{"go":[{"dir":"."},{"dir":"api","runs-on":["self-hosted","private-ci","docker"]}]}'`; got != want {
		t.Errorf("components = %s, want %s", got, want)
	}
	if got, want := inputOf(workflow, DockerRunsOnInput), `'["self-hosted","private-ci","docker"]'`; got != want {
		t.Errorf("%s = %s, want %s", DockerRunsOnInput, got, want)
	}

	release, err := runners.WithReleaseRuns("app", true)
	if err != nil {
		t.Fatalf("WithReleaseRuns: %v", err)
	}
	workflow = generate(release)
	if got, want := inputOf(workflow, "runs-on"), `${{ github.ref == 'refs/heads/main' && '["self-hosted","release","daemon-free"]' || '["self-hosted","private-ci","daemon-free"]' }}`; got != want {
		t.Errorf("runs-on = %s, want %s", got, want)
	}
	if got := inputOf(workflow, "components"); !strings.Contains(got, `"runs-on":["self-hosted","release","docker"]`) {
		t.Errorf("components on main ask no release seat for the docker component: %s", got)
	}
	if got, want := inputOf(workflow, DockerRunsOnInput), `${{ github.ref == 'refs/heads/main' && '["self-hosted","release","docker"]' || '["self-hosted","private-ci","docker"]' }}`; got != want {
		t.Errorf("%s = %s, want %s", DockerRunsOnInput, got, want)
	}

	docker, err := RunnersFor(true, []string{DockerLabel}, manifest)
	if err != nil {
		t.Fatalf("RunnersFor: %v", err)
	}
	workflow = generate(docker)
	if got, want := inputOf(workflow, "runs-on"), `'["self-hosted","private-ci","docker"]'`; got != want {
		t.Errorf("runs-on = %s, want %s", got, want)
	}
	if got, want := inputOf(workflow, "hooks-runs-on"), `'["self-hosted","private-ci","daemon-free"]'`; got != want {
		t.Errorf("hooks-runs-on = %s, want %s", got, want)
	}
	if got := inputOf(workflow, DockerRunsOnInput); got != "" {
		t.Errorf("%s = %s, want none beside a runs-on that already asks Docker seats", DockerRunsOnInput, got)
	}

	config := ActionlintConfig(manifest, runners.Jobs)
	for _, label := range []string{ReleaseLabel, DaemonFreeLabel, DockerLabel} {
		if !strings.Contains(config, "    - "+label+"\n") {
			t.Errorf("jactionlint would report %s as a typo:\n%s", label, config)
		}
	}
	if _, err := Everywhere(Hosted(manifest)).WithReleaseRuns("app", true); err == nil {
		t.Error("release sets were accepted on a hosted runner, where the job would queue for a day")
	}
}

// A swift package's tests run on macOS and again on Linux, and an app's on
// macOS alone. A package that lost its Linux entry would still pass, so only
// this names it. The macOS image is hosted, so a private repo is refused.
func TestASwiftPackageRunsOnMacOSAndLinuxAndAnAppOnMacOSAlone(t *testing.T) {
	manifest := testManifest(t)
	components := comps("swift", "ios", "swift", "package")
	isApp := func(component config.Component) bool { return component.Dir == "ios" }
	runners, err := Everywhere(Hosted(manifest)).WithSwift("app", manifest, components, isApp)
	if err != nil {
		t.Fatalf("WithSwift: %v", err)
	}
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, "", nil, Ungated, nil, runners, DockerChecks{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		Jobs map[string]struct {
			With map[string]string `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	want := fmt.Sprintf(`{"swift":[{"dir":"ios","runs-on":["%[1]s"]},{"dir":"package","runs-on":["%[1]s"]},{"dir":"package"}]}`, manifest.MacOSRunner)
	if got := parsed.Jobs[ValidateJob].With["components"]; got != want {
		t.Errorf("components = %s, want %s", got, want)
	}

	// A swift package whose validate.yml keeps a custom section in its job.
	kept := map[string]string{"after:swift-package": "      # > custom:after:swift-package - a tool\n      - run: echo tool"}
	if _, err := Generate(os.DirFS("blocks"), manifest, components, "", kept, Ungated, nil, runners, DockerChecks{}); err == nil {
		t.Error("Generate kept a swift package's job in the caller, which drops its Linux runner; want a refusal")
	}

	private, err := RunnersFor(true, nil, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := private.WithSwift("app", manifest, components, isApp); err == nil {
		t.Error("WithSwift on a private repo passed, want a refusal")
	}
}
