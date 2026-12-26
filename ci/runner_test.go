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
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t),
		comps("go", "api", "go", "cli", "vue", "web"), "", nil, Ungated, nil, Everywhere(SelfHosted))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	values := runsOnLines(workflow)
	if len(values) != 9 {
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
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t),
		comps("go", "api", "go", "cli", "vue", "web"), "", nil, Ungated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if strings.Contains(workflow, RunnerLabel) {
		t.Errorf("a public repo's workflow names %q:\n%s", RunnerLabel, workflow)
	}
	for _, value := range runsOnLines(workflow) {
		if value != string(hostedRunner(t)) {
			t.Errorf("runs-on = %q, want %q", value, hostedRunner(t))
		}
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
      labels: [ci-runners-fleet]
  hosted:
    runs-on: ubuntu-26.04
  matrix:
    runs-on: ${{ matrix.os }}
`
	if got, want := SelfHostedJobs(workflow), []string{"group", "label", "list"}; !slices.Equal(got, want) {
		t.Errorf("SelfHostedJobs = %v, want %v", got, want)
	}
}

// A declared label reaches every generated job, and a label that would leave
// every job queued is refused: one no self-hosted runner carries, or any label
// on a repo that takes the hosted image.
func TestRunnerLabelsJoinThePoolAndNoJobIsLeftWithoutARunner(t *testing.T) {
	manifest := testManifest(t)
	runner, err := RunnerFor(true, []string{DockerLabel}, manifest)
	if err != nil {
		t.Fatalf("RunnerFor: %v", err)
	}
	workflow, err := Generate(os.DirFS("blocks"), manifest,
		comps("go", "api", "vue", "web"), "", nil, Ungated, nil, Everywhere(runner))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, value := range runsOnLines(workflow) {
		if value != "[self-hosted, private-ci, docker]" {
			t.Errorf("runs-on = %q, want the pool with docker", value)
		}
	}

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
	workflow, err := Generate(os.DirFS("blocks"), manifest,
		comps("go", "api", "vue", "web"), "", nil, Ungated, nil, Everywhere(runner))
	if err != nil {
		t.Fatalf("Generate: %v", err)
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
		workflow, err := Generate(os.DirFS("blocks"), manifest, comps("go", "."), "", nil, Ungated, nil, Everywhere(runner))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}

		values := runsOnLines(workflow)
		if len(values) == 0 {
			t.Fatalf("%s: the workflow names no runner at all", runner)
		}
		label := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(values[0], "[self-hosted,"), "]"))

		config := ActionlintConfig(manifest, runner, "")
		var parsed struct {
			SelfHostedRunner struct {
				Labels []string `yaml:"labels"`
			} `yaml:"self-hosted-runner"`
		}
		if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
			t.Fatalf("the lint config is not valid YAML: %v", err)
		}

		if !slices.Contains(parsed.SelfHostedRunner.Labels, label) {
			t.Errorf("the workflow runs on %q and self-hosted-runner.labels is %v:\n%s",
				label, parsed.SelfHostedRunner.Labels, config)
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

		ast.Inspect(parsed, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || !isSelector(call.Fun, "ci", "Generate") || len(call.Args) == 0 {
				return true
			}
			runner := call.Args[len(call.Args)-1]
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

// The generated jobs are the ones the runner argument wrote, so none of them
// can be foreign. A finding on every job would be noise on every repo.
func TestAWorkflowEntirelyOnItsOwnRunnerNamesNothing(t *testing.T) {
	for _, runner := range []Runner{hostedRunner(t), SelfHosted} {
		workflow, err := Generate(os.DirFS("blocks"), testManifest(t),
			comps("go", "api", "vue", "web"), "", nil, false, nil, Everywhere(runner))
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if foreign := ForeignRunners(workflow, runner); len(foreign) != 0 {
			t.Errorf("%s: foreign = %v, want none", runner, foreign)
		}
	}
}

// The stamp is what answers "is this repo current", and a generated file
// without one reads as hand-written to every die that checks.
func TestTheLintConfigCarriesTheGeneratedStamp(t *testing.T) {
	manifest := testManifest(t)
	manifest.Version = 42
	config := ActionlintConfig(manifest, SelfHosted, "")
	if !strings.HasPrefix(config, "# forge-toolchain: 42\n") {
		t.Errorf("stamp missing or wrong: %q", strings.SplitN(config, "\n", 2)[0])
	}
}

// A repo with a Docker set and a daemon-free set sends its already-passed,
// hooks, added-findings and cancel jobs to the second by name, and every
// component's job keeps asking for the daemon.
func TestAHooksRunnerSetMovesOnlyTheJobsThatStartNoContainer(t *testing.T) {
	manifest := testManifest(t)
	runners, err := RunnersFor(true, []string{DockerLabel}, "", "ci-runners-fleet", manifest)
	if err != nil {
		t.Fatalf("RunnersFor: %v", err)
	}
	components := comps("go", ".")
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, owedConfig(t, components), nil, Ungated, nil, runners)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	set := "[self-hosted, private-ci, ci-runners-fleet]"
	if got, want := runsOnLines(workflow), []string{set, "[self-hosted, private-ci, docker]", set, set, set, set, set}; !slices.Equal(got, want) {
		t.Errorf("runs-on = %q, want %q", got, want)
	}
	if foreign := ForeignRunners(workflow, runners.Jobs); len(foreign) > 0 {
		t.Errorf("the hooks job read as foreign: %q", foreign)
	}
	if config := ActionlintConfig(manifest, runners.Jobs, "ci-runners-fleet"); !strings.Contains(config, "    - ci-runners-fleet\n") {
		t.Errorf("jactionlint would report the set's name as a typo:\n%s", config)
	}

	if _, err := RunnersFor(true, nil, "", "docker-ci-runners-fleet", manifest); err == nil {
		t.Error("a set outside the daemon-free prefix was accepted")
	}
	if _, err := RunnersFor(false, nil, "", "ci-runners-fleet", manifest); err == nil {
		t.Error("a scale set was accepted on a hosted runner, where the job would queue for a day")
	}
}

// A repo whose generated jobs start no container sends every one of them to its
// daemon-free set by name, so none takes a Docker slot.
func TestARunnerSetMovesEveryGeneratedJob(t *testing.T) {
	manifest := testManifest(t)
	runners, err := RunnersFor(true, nil, "ci-runners-app", "", manifest)
	if err != nil {
		t.Fatalf("RunnersFor: %v", err)
	}
	components := comps("go", ".")
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, owedConfig(t, components), nil, Ungated, nil, runners)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	set := "[self-hosted, private-ci, ci-runners-app]"
	if got, want := runsOnLines(workflow), []string{set, set, set, set, set, set, set}; !slices.Equal(got, want) {
		t.Errorf("runs-on = %q, want %q", got, want)
	}
	if _, err := RunnersFor(true, []string{DockerLabel}, "ci-runners-app", "", manifest); err == nil {
		t.Error("a runner set was accepted beside the docker label, which a daemon-free set lacks")
	}
}

// A repo keeping release sets sends each job's runs on main to the release twin
// of its own set, its Docker one under the name the repo declares, and keeps
// every other run on its own runner.
func TestEachJobTakesItsReleaseSetOnMainAndItsOwnRunnerElsewhere(t *testing.T) {
	manifest := testManifest(t)
	runners, err := RunnersFor(true, []string{DockerLabel}, "", "ci-runners-app", manifest)
	if err == nil {
		runners, err = runners.WithReleaseSets("app", "docker-ci-runners-short-release")
	}
	if err != nil {
		t.Fatalf("runners: %v", err)
	}
	components := comps("go", ".")
	workflow, err := Generate(os.DirFS("blocks"), manifest, components, owedConfig(t, components), nil, Gated, nil, runners)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	daemonFree := `${{ github.ref == 'refs/heads/main' && fromJSON('["self-hosted","ci-runners-app-release"]') || fromJSON('["self-hosted","private-ci","ci-runners-app"]') }}`
	want := []string{
		daemonFree,
		`${{ github.ref == 'refs/heads/main' && fromJSON('["self-hosted","docker-ci-runners-short-release"]') || fromJSON('["self-hosted","private-ci","docker"]') }}`,
		daemonFree,
		daemonFree,
		daemonFree,
		daemonFree,
		daemonFree,
	}
	if got := runsOnLines(workflow); !slices.Equal(got, want) {
		t.Errorf("runs-on = %q, want %q", got, want)
	}
	if foreign := ForeignRunners(workflow, runners.Jobs); len(foreign) > 0 {
		t.Errorf("a generated job read as foreign: %q", foreign)
	}
	config := ActionlintConfig(manifest, runners.Jobs, append([]string{"", "ci-runners-app"}, runners.ReleaseSetLabels()...)...)
	for _, label := range []string{"ci-runners-app-release", "docker-ci-runners-short-release"} {
		if !strings.Contains(config, "    - "+label+"\n") {
			t.Errorf("jactionlint would report %s as a typo:\n%s", label, config)
		}
	}
	if _, err := Everywhere(Hosted(manifest)).WithReleaseSets("app", ""); err == nil {
		t.Error("release sets were accepted on a hosted runner, where the job would queue for a day")
	}
}
