package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/goselfupdate/autoupdate"

	"github.com/datapointchris/forge/gitenv"
)

// A session in a worktree passes --checkout so forge writes where it commits,
// and a run given no -F must not sweep every other repo at its registry path.
func TestCheckoutActsOnTheWorktreeAndSelectsOnlyItsRepo(t *testing.T) {
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	primary, unregistered := t.TempDir(), t.TempDir()
	for _, dir := range []string{primary, unregistered} {
		git(dir, "init", "--quiet")
		git(dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "-m", "init")
	}
	worktree := filepath.Join(t.TempDir(), "app-side")
	git(primary, "worktree", "add", "--quiet", "-b", "side", worktree)
	if err := os.Mkdir(filepath.Join(worktree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	registry := filepath.Join(t.TempDir(), "repos.json")
	body := `{"owner": "me", "repos": [
		{"name": "app", "path": "` + primary + `", "status": "active", "owner": "me"},
		{"name": "other", "path": "` + t.TempDir() + `", "status": "active", "owner": "me"}]}`
	if err := os.WriteFile(registry, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfgPath, checkoutPaths, repos.asJSON, repos.filterNames = "", nil, false, nil })

	listed := func(checkout string) ([]struct{ Name, Path string }, error) {
		var out bytes.Buffer
		original := os.Args
		os.Args = []string{"forge", "repos", "list", "--json", "-c", registry, "--checkout", checkout}
		rootCmd.SetOut(&out)
		rootCmd.SetErr(&bytes.Buffer{})
		t.Cleanup(func() { os.Args = original; rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
		if err := run(autoupdate.Config{Suppress: true}); err != nil {
			return nil, err
		}
		var rows []struct{ Name, Path string }
		err := json.Unmarshal(out.Bytes(), &rows)
		return rows, err
	}

	rows, err := listed(filepath.Join(worktree, "sub"))
	if err != nil {
		t.Fatal(err)
	}
	wantPath, _ := filepath.EvalSymlinks(worktree)
	if len(rows) != 1 || rows[0].Name != "app" || rows[0].Path != wantPath {
		t.Errorf("--checkout <worktree>/sub listed %+v, want only app at %s", rows, wantPath)
	}

	if _, err := listed(unregistered); !errors.Is(err, goclikit.ErrUsage) {
		t.Errorf("--checkout of a repo no registry entry names = %v, want a usage error", err)
	}
}
