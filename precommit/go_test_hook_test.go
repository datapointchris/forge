package precommit

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/gitenv"
)

// goTestHook is the go-test-repo-mod hook the shipped Go block generates.
type goTestHook struct {
	Entry         string   `yaml:"entry"`
	Args          []string `yaml:"args"`
	Files         *string  `yaml:"files"`
	PassFilenames bool     `yaml:"pass_filenames"`
	RequireSerial bool     `yaml:"require_serial"`
}

func generatedGoTestHook(t *testing.T) goTestHook {
	t.Helper()
	config, err := Generate(realBlocks(t), testToolchain(t), detected("go"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Repos []struct {
			Hooks []struct {
				ID         string `yaml:"id"`
				goTestHook `yaml:",inline"`
			} `yaml:"hooks"`
		} `yaml:"repos"`
	}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		t.Fatal(err)
	}
	for _, repo := range parsed.Repos {
		for _, hook := range repo.Hooks {
			if hook.ID == "go-test-repo-mod" {
				return hook.goTestHook
			}
		}
	}
	t.Fatal("the go block generated no go-test-repo-mod hook")
	return goTestHook{}
}

// scratchGoRepo writes files into a new git repo, stages them all, and places
// the hook's script at the path its entry names, as the precommit die does.
func scratchGoRepo(t *testing.T, hook goTestHook, files map[string]string) string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("..", "pre-commit", "scripts", "go-test-affected-packages"))
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		write(name, content, 0o644)
	}
	write(hook.Entry, string(script), 0o755)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo
}

// runGoTestHook runs the hook as pre-commit does: its entry, then its args,
// then the staged files.
func runGoTestHook(t *testing.T, hook goTestHook, repo string, env []string, staged ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(repo, hook.Entry), append(slices.Clone(hook.Args), staged...)...)
	cmd.Dir = repo
	cmd.Env = append(gitenv.WithoutRepoTarget(os.Environ()), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the hook on %v failed: %v\n%s", staged, err, out)
	}
	return string(out)
}

// A repo lists the variables its environment sets anew at each run in
// .go-test-unset-variables, and git sets the commit's author date for every
// hook. The hook's go test must run without them, keep every other variable,
// and so reuse its result when only one of those values moves.
func TestTheGoTestHookRunsWithoutTheListedVariablesAndKeepsItsResult(t *testing.T) {
	hook := generatedGoTestHook(t)
	repo := scratchGoRepo(t, hook, map[string]string{
		"go.mod": "module scratch\n\ngo 1.22\n",
		"scratch_test.go": `package scratch

import (
	"os"
	"testing"
)

func TestReadsTheListedTheGitAndOneKeptVariable(t *testing.T) {
	for _, name := range []string{"SCRATCH_PER_RUN", "GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"} {
		if value := os.Getenv(name); value != "" {
			t.Fatalf("%s reached go test as %q", name, value)
		}
	}
	if value := os.Getenv("SCRATCH_KEPT"); value != "kept" {
		t.Fatalf("SCRATCH_KEPT reached go test as %q", value)
	}
}
`,
		".go-test-unset-variables": "# set anew at each run\nSCRATCH_PER_RUN  # the run's id\n",
	})
	run := func(value string) string {
		t.Helper()
		return runGoTestHook(t, hook, repo, []string{
			"SCRATCH_PER_RUN=" + value, "SCRATCH_KEPT=kept",
			"GIT_AUTHOR_DATE=@" + value + " +0000", "GIT_COMMITTER_DATE=@" + value + " +0000",
		}, "scratch_test.go")
	}
	run("1700000000")
	if out := run("1700000001"); !strings.Contains(out, "(cached)") {
		t.Fatalf("a new run id or commit date made the hook's go test run again rather than reuse its result:\n%s", out)
	}
}

// The hook tests only the packages a commit's staged files reach, and the
// whole module where a staged file could reach any package.
func TestTheGoTestHookTestsThePackagesTheStagedFilesReach(t *testing.T) {
	hook := generatedGoTestHook(t)
	if hook.Files == nil || *hook.Files != "" || !hook.PassFilenames || !hook.RequireSerial {
		t.Fatalf("the hook must take every staged file in one run, and is %+v", hook)
	}
	repo := scratchGoRepo(t, hook, map[string]string{
		"go.mod":       "module scratch\n\ngo 1.22\n",
		"leaf/leaf.go": "package leaf\n\nfunc Value() int { return 1 }\n",
		"leaf/leaf_test.go": `package leaf

import (
	_ "embed"
	"testing"
)

//go:embed golden.txt
var golden string

func TestValue(t *testing.T) {
	if Value() != 1 || golden != "1\n" {
		t.Fatal(Value(), golden)
	}
}
`,
		"leaf/golden.txt":     "1\n",
		"mid/mid.go":          "package mid\n\nimport \"scratch/leaf\"\n\nfunc Value() int { return leaf.Value() + 1 }\n",
		"mid/mid_test.go":     "package mid\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) { _ = Value() }\n",
		"top/top.go":          "package top\n\nimport \"scratch/mid\"\n\nfunc Value() int { return mid.Value() + 1 }\n",
		"top/top_test.go":     "package top\n\nimport \"testing\"\n\nfunc TestValue(t *testing.T) { _ = Value() }\n",
		"checker/checker.go":  "package checker\n",
		"checker/use_test.go": "package checker\n\nimport (\n\t\"testing\"\n\n\t\"scratch/leaf\"\n)\n\nfunc TestLeaf(t *testing.T) { _ = leaf.Value() }\n",
		"other/other.go":      "package other\n",
		"other/other_test.go": "package other\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) {}\n",
	})
	every := []string{"scratch/checker", "scratch/leaf", "scratch/mid", "scratch/other", "scratch/top"}
	for _, tc := range []struct {
		name   string
		staged string
		want   []string
	}{
		{
			"a leaf package tests it and each package whose tests link it", "leaf/leaf.go",
			[]string{"scratch/checker", "scratch/leaf", "scratch/mid", "scratch/top"},
		},
		{"go.mod tests the whole module", "go.mod", every},
		{"a file a test embeds tests the whole module", "leaf/golden.txt", every},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := testedPackages(runGoTestHook(t, hook, repo, nil, tc.staged)); !slices.Equal(got, tc.want) {
				t.Errorf("staging %s tested %v; expected %v", tc.staged, got, tc.want)
			}
		})
	}
}

// testedPackages reads the packages a go test run reported a result for.
func testedPackages(out string) []string {
	var tested []string
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "ok" {
			tested = append(tested, fields[1])
		}
	}
	slices.Sort(tested)
	return tested
}

// A block lands in every repo whose stack it serves, universal tools' repos
// among them, and those name nothing of the fleet's.
func TestNoBlockNamesAFleetVariable(t *testing.T) {
	blocks := realBlocks(t)
	err := fs.WalkDir(blocks, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(blocks, path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "FLEET_") {
			t.Errorf("block %s names a FLEET_ variable", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
