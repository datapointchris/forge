package ci

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/gitenv"
)

// gateScript is the added-findings job's step that reads Trivy, as the
// workflow generated for runner writes it.
func gateScript(t *testing.T, runner Runner) string {
	t.Helper()
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("python", "."), "", nil, Ungated, nil, Everywhere(runner))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		Jobs map[string]struct {
			Steps []struct {
				Env map[string]string `yaml:"env"`
				Run string            `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	for _, step := range parsed.Jobs[AddedFindingsJob].Steps {
		if step.Env["PUSH_BEFORE"] == "${{ github.event.before }}" {
			return step.Run
		}
	}
	t.Fatalf("no %s step reads the push's before:\n%s", AddedFindingsJob, workflow)
	return ""
}

// origin stands in for the repo on GitHub, holding the commits a test builds.
type origin struct {
	t   *testing.T
	dir string
}

func newOrigin(t *testing.T) origin {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "uploadpack.allowAnySHA1InWant", "true")
	return origin{t: t, dir: dir}
}

// commit makes files the whole tree of a commit on the current branch.
func (o origin) commit(files map[string]string) string {
	o.t.Helper()
	entries, _ := os.ReadDir(o.dir)
	for _, entry := range entries {
		if entry.Name() != ".git" {
			_ = os.RemoveAll(filepath.Join(o.dir, entry.Name()))
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(o.dir, name), []byte(body), 0o644); err != nil {
			o.t.Fatal(err)
		}
	}
	gitRun(o.t, o.dir, "add", "-A")
	gitRun(o.t, o.dir, "commit", "-q", "--allow-empty", "-m", "tree")
	return strings.TrimSpace(gitRun(o.t, o.dir, "rev-parse", "HEAD"))
}

// cloned is origin's HEAD, cloned one commit deep as actions/checkout leaves it.
func (o origin) cloned() string {
	o.t.Helper()
	work := filepath.Join(o.t.TempDir(), "work")
	gitRun(o.t, "", "clone", "-q", "--depth", "1", "file://"+o.dir, work)
	return work
}

// checkedOut is a repo whose origin holds base and then head, cloned one commit
// deep. It returns the clone and base's commit.
func checkedOut(t *testing.T, base, head map[string]string) (string, string) {
	t.Helper()
	o := newOrigin(t)
	from := o.commit(base)
	o.commit(head)
	return o.cloned(), from
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Env = append(gitenv.WithoutRepoTarget(os.Environ()),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// gateRun is one run of the gate's script and what it left.
type gateRun struct {
	output  string
	failed  bool
	calls   string
	summary string
}

// runGate runs script in work as the runner runs a step, with the stand-in
// trivy on PATH and env over a push naming no base.
func runGate(t *testing.T, script, work string, env ...string) gateRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed, and the gate's script reads Trivy's report with it")
	}
	stand, err := filepath.Abs("testdata/added-findings")
	if err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	calls := filepath.Join(temp, "trivy-calls")
	summary := filepath.Join(temp, "summary.md")
	runnerTemp := filepath.Join(temp, "runner")
	if err := os.Mkdir(runnerTemp, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
	cmd.Dir = work
	cmd.Env = append(gitenv.WithoutRepoTarget(os.Environ()),
		"PATH="+stand+string(os.PathListSeparator)+os.Getenv("PATH"),
		"RUNNER_TEMP="+runnerTemp,
		"GITHUB_STEP_SUMMARY="+summary,
		"FAKE_TRIVY_CALLS="+calls,
		"FAKE_TRIVY_READING="+filepath.Join(stand, "trivy-0.77.0-fs.json"),
		"FAKE_TRIVY_DB_UNREACHABLE=",
		"GITHUB_EVENT_NAME=push",
		"PUSH_BEFORE=",
		"TRIVY_DB_KEPT_DIR=",
	)
	cmd.Env = append(cmd.Env, env...)
	out, runErr := cmd.CombinedOutput()
	logged, _ := os.ReadFile(calls)
	written, _ := os.ReadFile(summary)
	return gateRun{output: string(out), failed: runErr != nil, calls: string(logged), summary: string(written)}
}

var (
	heldPin  = map[string]string{"requirements.txt": "jinja2==2.10\n", "README.md": "one\n"}
	addedPin = map[string]string{"requirements.txt": "jinja2==2.10\npyyaml==5.3\n", "README.md": "one\n", "Dockerfile": "FROM alpine:3.10\n"}
)

// jinja2 2.10's CVE stands for one published after the base pinned it: both
// readings hold it. pyyaml 5.3 and a Dockerfile running as root are what the
// head adds.
func TestTheAddedFindingsJobFailsOnlyOnAFindingTheBaseLacks(t *testing.T) {
	script := gateScript(t, hostedRunner(t))

	for name, c := range map[string]struct {
		head  map[string]string
		event func(base string) []string
		fails bool
	}{
		"a direct push adding a pin": {addedPin, func(base string) []string { return []string{"PUSH_BEFORE=" + base} }, true},
		"a push changing nothing a scan reads": {
			map[string]string{"requirements.txt": "jinja2==2.10\n", "README.md": "two\n"},
			func(base string) []string { return []string{"PUSH_BEFORE=" + base} }, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			work, base := checkedOut(t, heldPin, c.head)
			run := runGate(t, script, work, c.event(base)...)
			if run.failed != c.fails {
				t.Fatalf("failed = %v, want %v:\n%s", run.failed, c.fails, run.output)
			}
			if strings.Contains(run.output, "CVE-2019-10906") {
				t.Errorf("the base's own finding was reported as added:\n%s", run.output)
			}
			if !c.fails {
				return
			}
			for _, want := range []string{"::error file=requirements.txt::CVE-2020-14343", "::error file=Dockerfile::DS-0002"} {
				if !strings.Contains(run.output, want) {
					t.Errorf("missing %q:\n%s", want, run.output)
				}
			}
			if !strings.Contains(run.summary, "CVE-2020-1747") {
				t.Errorf("the run's summary does not list the added findings:\n%s", run.summary)
			}
		})
	}
}

// The base branch can move past a pull request's base.sha before its run.
// GitHub's merge ref then holds the base branch's later Dockerfile, which the
// gate must not count as the pull request's. The pull request adds pyyaml.
func TestAPullRequestsGateComparesWithTheBaseItMergedOnto(t *testing.T) {
	o := newOrigin(t)
	stale := o.commit(heldPin)
	gitRun(t, o.dir, "switch", "-q", "-c", "pull")
	o.commit(map[string]string{"requirements.txt": addedPin["requirements.txt"], "README.md": "one\n"})
	gitRun(t, o.dir, "switch", "-q", "main")
	o.commit(map[string]string{"requirements.txt": heldPin["requirements.txt"], "README.md": "one\n", "Dockerfile": addedPin["Dockerfile"]})
	gitRun(t, o.dir, "merge", "-q", "--no-ff", "-m", "merge", "pull")

	run := runGate(t, gateScript(t, hostedRunner(t)), o.cloned(), "GITHUB_EVENT_NAME=pull_request", "PUSH_BEFORE="+stale)
	if !run.failed || !strings.Contains(run.output, "::error file=requirements.txt::CVE-2020-14343") {
		t.Fatalf("the gate did not fail on the pull request's own pin:\n%s", run.output)
	}
	if strings.Contains(run.output, "DS-0002") {
		t.Errorf("the base branch's Dockerfile counted as the pull request's:\n%s", run.output)
	}
}

// A registry outage would otherwise fail every push, so a database that did not
// download passes the change unscanned.
func TestAGateWhoseDatabaseDidNotDownloadPassesUnscanned(t *testing.T) {
	work, base := checkedOut(t, heldPin, addedPin)
	run := runGate(t, gateScript(t, hostedRunner(t)), work, "PUSH_BEFORE="+base, "FAKE_TRIVY_DB_UNREACHABLE=yes")
	if run.failed {
		t.Fatalf("the gate failed with no database:\n%s", run.output)
	}
	if strings.Contains(run.calls, "--scanners") {
		t.Errorf("the gate scanned with no database:\n%s", run.calls)
	}
}

// A runner naming a kept directory downloads the database once a day.
func TestASecondGateRunInADayReadsTheDatabaseItKept(t *testing.T) {
	kept := t.TempDir()
	script := gateScript(t, SelfHosted)
	var downloads int
	for range 2 {
		work, base := checkedOut(t, heldPin, heldPin)
		run := runGate(t, script, work, "PUSH_BEFORE="+base, "TRIVY_DB_KEPT_DIR="+kept)
		if run.failed {
			t.Fatalf("the gate failed:\n%s", run.output)
		}
		downloads += strings.Count(run.calls, "--download-db-only")
	}
	if downloads != 1 {
		t.Errorf("downloaded the database %d times in one day, want once", downloads)
	}
}
