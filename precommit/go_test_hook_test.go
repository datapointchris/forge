package precommit

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// goTestEntry is the command the shipped Go block gives its go-test-repo-mod hook.
func goTestEntry(t *testing.T) string {
	t.Helper()
	config, err := Generate(realBlocks(t), testToolchain(t), detected("go"), nil, Observed{Versioning: Versioned})
	if err != nil {
		t.Fatal(err)
	}
	for _, hook := range GeneratedHooks(config) {
		if hook.ID == "go-test-repo-mod" {
			return hook.Entry
		}
	}
	t.Fatal("the go block generated no go-test-repo-mod hook")
	return ""
}

// A repo lists the variables its environment sets anew at each run in
// .go-test-unset-variables. The hook's go test must run without them, keep
// every other variable, and so reuse its result when only a listed value moves.
func TestTheGoTestHookRunsWithoutTheListedVariablesAndKeepsItsResult(t *testing.T) {
	repo := t.TempDir()
	files := map[string]string{
		"go.mod": "module scratch\n\ngo 1.22\n",
		"scratch_test.go": `package scratch

import (
	"os"
	"testing"
)

func TestReadsOneListedAndOneKeptVariable(t *testing.T) {
	if value := os.Getenv("SCRATCH_PER_RUN"); value != "" {
		t.Fatalf("SCRATCH_PER_RUN reached go test as %q", value)
	}
	if value := os.Getenv("SCRATCH_KEPT"); value != "kept" {
		t.Fatalf("SCRATCH_KEPT reached go test as %q", value)
	}
}
`,
		".go-test-unset-variables": "# set anew at each run\nSCRATCH_PER_RUN  # the run's id\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entry := goTestEntry(t)
	run := func(value string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bash", "-c", entry+" -short")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "SCRATCH_PER_RUN="+value, "SCRATCH_KEPT=kept")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the hook's go test under SCRATCH_PER_RUN=%s failed: %v\n%s", value, err, out)
		}
		return string(out)
	}
	run("first-run")
	if out := run("second-run"); !strings.Contains(out, "(cached)") {
		t.Fatalf("a new SCRATCH_PER_RUN made the hook's go test run again rather than reuse its result:\n%s", out)
	}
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
