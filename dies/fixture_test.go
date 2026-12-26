package dies

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// TestMain drops the git variables a hook exports before any test runs.
//
// These tests build throwaway repos and shell out to git inside them, and git
// reads GIT_DIR and GIT_INDEX_FILE from the environment ahead of the working
// directory. Run from a pre-commit hook — which is how `go test ./...` runs on
// every commit that touches Go — those name *forge's* repo, so every fixture's
// `git add`/`git commit` operated on the real checkout instead of the temp one
// and failed on its lock or its hooks.
//
// It reproduces nowhere else: standalone, `pre-commit run --all-files`, and CI
// all leave them unset, so the suite passed everywhere except inside the commit
// it was gating. Unset here rather than in the helper, so a test added later
// cannot reintroduce it by spawning git some other way.
func TestMain(m *testing.M) {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "unset %s: %s\n", name, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

// repoRoot walks up to the directory holding go.mod.
//
// Deliberately independent of the bash-era helpers: a Go die is exercised in
// process, so a test needs neither `forge` on PATH nor an XDG_DATA_HOME
// registry, and depending on that scaffolding would keep it alive after the
// scripts it served are gone.
func repoRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("cwd: %s", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// testAssets reads the real blocks and configs off disk, so a die is tested
// against what actually ships. The manifest is the test fixture, because no real
// pin ships with forge.
func testAssets(t *testing.T) reconcile.Assets {
	t.Helper()

	root := repoRoot(t)
	preCommit := os.DirFS(filepath.Join(root, "pre-commit"))

	manifest, err := toolchain.Load(os.DirFS(filepath.Join(root, "toolchain", "testdata")))
	if err != nil {
		t.Fatalf("loading toolchain: %s", err)
	}

	blocks := os.DirFS(filepath.Join(root, "ci", "blocks"))
	return reconcile.Assets{
		PreCommit: preCommit,
		CI:        blocks,
		CIScripts: os.DirFS(filepath.Join(root, "ci", "scripts")),
		Manifest:  manifest,
		// The release a caller pins is the one forge renders at this commit.
		SharedValidate: func(context.Context, string) (string, error) {
			return ci.GenerateSharedValidate(blocks, manifest)
		},
	}
}

// blockStages are the stages the shipped pre-commit blocks run at.
var blockStages = []string{"pre-commit", "commit-msg"}

// fixture builds a repo in a temp directory and the Target that addresses it.
//
// `git init` rather than a bare .git directory, because the dies ask git what
// the repo tracks and where its hooks run from, and a die whose git cannot
// answer refuses the repo. Nothing is staged, so git tracks no file here.
//
// The hook stubs matter. Without them the precommit die correctly reports every
// declared stage as uninstalled, and applying that runs `pre-commit install
// --install-hooks` — an external tool and a network fetch, in a suite that must
// stay runnable with neither. An installed repo is also the steady state the
// other assertions are about.
func fixture(t *testing.T, declared *config.Toolchain, files map[string]string) reconcile.Target {
	t.Helper()

	target := unversionedFixture(t, declared, files)
	if _, err := runIn(t.Context(), target.Repo.Path, "git", "init", "-q"); err != nil {
		t.Fatalf("git init: %s", err)
	}
	hooks := target.Path(".git", "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatalf("mkdir .git/hooks: %s", err)
	}
	for _, stage := range blockStages {
		stub := "#!/usr/bin/env bash\n# installed by pre-commit\n"
		if err := os.WriteFile(filepath.Join(hooks, stage), []byte(stub), 0o755); err != nil {
			t.Fatalf("write hook %s: %s", stage, err)
		}
	}
	return target
}

// unversionedFixture is the same sandbox without a .git, addressing a directory
// forge maintains but git does not version.
func unversionedFixture(t *testing.T, declared *config.Toolchain, files map[string]string) reconcile.Target {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %s", dir, err)
	}

	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %s", path, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %s", path, err)
		}
	}

	repo := config.Repo{Name: "fixture", Path: dir, Toolchain: declared}
	return reconcile.Target{
		Repo:   repo,
		Assets: testAssets(t),
		Config: &config.SyncerConfig{Repos: []config.Repo{repo}},
	}
}

// sandbox is the temp directory holding both the fixture repo and its sync
// base — everything a die is allowed to touch.
func sandbox(target reconcile.Target) string { return filepath.Dir(target.Repo.Path) }

func stacks(names ...string) *config.Toolchain {
	declared := &config.Toolchain{}
	for _, name := range names {
		declared.Components = append(declared.Components, config.Component{Stack: name, Dir: "."})
	}
	return declared
}

// snapshot records every file under dir by path and content, so a later
// comparison catches a modification, a deletion and a newly created file alike.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()

	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		tree[rel] = string(content)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotting %s: %s", dir, err)
	}
	return tree
}

func lines(t *testing.T, path string) []string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %s", path, err)
	}

	var kept []string
	for _, line := range splitLines(string(content)) {
		if line != "" {
			kept = append(kept, line)
		}
	}
	return kept
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := range len(s) {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func has(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}
	return false
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %s", path, err)
	}
	return string(content)
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

func shellcheckException(rule, reason string) config.ShellcheckException {
	return config.ShellcheckException{Rule: rule, Reason: reason}
}
