package dies

import (
	"os"
	"strings"
	"testing"

	"github.com/datapointchris/forge/reconcile"
)

// trackAll stages everything in the fixture, because shebangScripts enumerates
// what git tracks and the fixture tracks nothing.
func trackAll(t *testing.T, target reconcile.Target) {
	ctx := t.Context()
	t.Helper()
	if _, err := runIn(ctx, target.Repo.Path, "git", "add", "-A"); err != nil {
		t.Fatalf("git add: %s", err)
	}
}

// The scan is what makes a `uv run --script` app reachable. Selecting it by
// extension or by identify's tags cannot: it has no extension, and its shebang
// names uv.
func TestShebangScriptsFindsWhatIdentifyCannotTag(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("python"), map[string]string{
		"apps/worktree":  "#!/usr/bin/env -S uv run --script\nimport os\n",
		"apps/notes":     "#!/usr/bin/env bash\necho hi\n",
		"apps/legacy":    "#!/usr/bin/python3\nimport os\n",
		"tools/build.py": "#!/usr/bin/env -S uv run --script\nimport os\n",
		"README.md":      "# fixture\n",
	})
	trackAll(t, target)

	got, err := shebangScripts(ctx, target)
	if err != nil {
		t.Fatalf("shebangScripts: %s", err)
	}

	want := []string{"apps/worktree"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("shebangScripts = %v, want %v", got, want)
	}
}

// A maintained directory has no index to enumerate, and can be a home
// directory. Walking one on every check is not a cost this finding is worth.
func TestShebangScriptsSkipsAnUnversionedTarget(t *testing.T) {
	ctx := t.Context()
	target := unversionedFixture(t, stacks("python"), map[string]string{
		"apps/worktree": "#!/usr/bin/env -S uv run --script\nimport os\n",
	})

	if got, err := shebangScripts(ctx, target); got != nil || err != nil {
		t.Errorf("shebangScripts = %v, %v, want nothing for a target git does not version", got, err)
	}
}

// The generated config has to name the scripts, or the hooks are installed
// against a pattern that matches nothing and every commit reports them passing.
func TestPreCommitConfigReachesTheScannedScripts(t *testing.T) {
	target := fixture(t, stacks("python"), map[string]string{
		"apps/worktree": "#!/usr/bin/env -S uv run --script\nimport os\n",
	})
	trackAll(t, target)

	applyAll(t, target, PreCommit{})

	generated := readFile(t, target.Path(".pre-commit-config.yaml"))
	if !strings.Contains(generated, "mypy-scripts") {
		t.Errorf("the script hooks are missing from the config:\n%s", generated)
	}
	if !strings.Contains(generated, `files: '^(apps/worktree)$'`) {
		t.Errorf("the scanned path did not reach the config:\n%s", generated)
	}
}

// A git that cannot list the repo's files has not said there are no scripts. A
// config generated from that answer drops the script hooks, so the die refuses
// the repo and leaves the config as it stands.
func TestPreCommitRefusesARepoWhoseFilesGitCannotList(t *testing.T) {
	target := fixture(t, stacks("python"), map[string]string{
		"apps/worktree": "#!/usr/bin/env -S uv run --script\nimport os\n",
	})
	trackAll(t, target)
	applyAll(t, target, PreCommit{})
	before := readFile(t, target.Path(".pre-commit-config.yaml"))

	if err := os.Remove(target.Path(".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	measured := reconcile.Assess(t.Context(), target, PreCommit{})
	if measured.Refusal == "" {
		t.Errorf("the die answered for a repo git could not list: %+v", measured.Changes)
	}
	reconcile.Apply(t.Context(), measured)
	if after := readFile(t, target.Path(".pre-commit-config.yaml")); after != before {
		t.Errorf("the config was rewritten without git's listing:\n%s", after)
	}
}

// Without a Python component the block's hooks have no project to take their
// settings from, so the config leaves it out and check names the declaration
// that is missing instead.
func TestPreCommitReportsScriptsInARepoDeclaringNoPython(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks(), map[string]string{
		"apps/worktree": "#!/usr/bin/env -S uv run --script\nimport os\n",
	})
	trackAll(t, target)

	measured := reconcile.Assess(ctx, target, PreCommit{})
	found := false
	for _, change := range measured.Changes {
		if change.Item == "python-scripts block" && change.Repair == reconcile.ByHand {
			found = true
		}
	}
	if !found {
		t.Errorf("no ByHand finding for the scripts; changes: %+v", measured.Changes)
	}

	reconcile.Apply(ctx, measured)
	if generated := readFile(t, target.Path(".pre-commit-config.yaml")); strings.Contains(generated, "mypy-scripts") {
		t.Errorf("a repo declaring no Python got the script block:\n%s", generated)
	}
}

// A repo with no such file is every repo but one. The block appearing there
// would be three hooks that can never fire, and pre-commit reports a hook that
// matched nothing as passing.
func TestPreCommitLeavesTheScriptBlockOutOfAnOrdinaryRepo(t *testing.T) {
	target := fixture(t, stacks("python"), map[string]string{
		"tools/build.py": "import os\n",
	})
	trackAll(t, target)

	applyAll(t, target, PreCommit{})

	generated := readFile(t, target.Path(".pre-commit-config.yaml"))
	if strings.Contains(generated, "python-scripts") {
		t.Errorf("a repo with no untagged scripts got the block anyway:\n%s", generated)
	}
}
