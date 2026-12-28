package precommit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/datapointchris/forge/gitenv"
)

// Each run a user meets names its base differently: a commit compares with
// HEAD, a pull request with its merge's first parent, a push with the commit it
// moved from, and a hand-started run with the newest release tag. A stand-in
// oasdiff records the copy it was handed as the base, so each case reads which
// commit the script compared against. Each case edits the checkout's document,
// because a document matching its base copy is not compared.
func TestTheOpenAPIScriptComparesWithTheBaseEachRunNames(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "pre-commit", "scripts", "openapi-breaking"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	bin := filepath.Join(dir, "bin")
	record := filepath.Join(dir, "base-copy")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	standIn := "#!/usr/bin/env bash\ncat \"$6\" > \"$OASDIFF_RECORD\"\n" +
		"case \" ${OASDIFF_FAIL_AGAINST:-} \" in *\" $(cat \"$6\") \"*) exit 1 ;; esac\n" +
		"exit \"${OASDIFF_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "oasdiff"), []byte(standIn), 0o755); err != nil {
		t.Fatal(err)
	}

	baseEnv := []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "OASDIFF_RECORD=" + record}
	for _, entry := range gitenv.WithoutRepoTarget(os.Environ()) {
		name, _, _ := strings.Cut(entry, "=")
		if name != "PATH" && !strings.HasPrefix(name, "GITHUB_") && name != "PRE_COMMIT_FROM_REF" {
			baseEnv = append(baseEnv, entry)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = append(slices.Clone(baseEnv), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commitSpec := func(content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "openapi.json"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "openapi.json")
		git("commit", "-q", "-m", content)
		return git("rev-parse", "HEAD")
	}

	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("remote", "add", "origin", repo)
	git("commit", "-q", "--allow-empty", "-m", "before the document")
	empty := git("rev-parse", "HEAD")
	first := commitSpec("v1")
	git("tag", "client/v1.2.0")
	commitSpec("v2")
	git("tag", "client/v1.10.0")
	tip := commitSpec("v3")
	git("switch", "-q", "-c", "feature")
	commitSpec("v4")
	git("switch", "-q", "main")
	git("merge", "-q", "--no-ff", "-m", "merge", "feature")
	merge := git("rev-parse", "HEAD")
	event := filepath.Join(dir, "event.json")
	if err := os.WriteFile(event, []byte(`{"before": "`+first+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// A url rewrite sends origin to a path holding no repo, as an outage does.
	unreachableOrigin := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + filepath.Join(dir, "no-origin") + ".insteadOf", "GIT_CONFIG_VALUE_0=" + repo}

	cases := []struct {
		name     string
		head     string
		merging  string
		env      []string
		args     []string
		deleted  bool
		wantBase string
		wantExit int
	}{
		{name: "a commit compares with HEAD", head: tip, wantBase: "v3"},
		{name: "pre-commit's from-ref outranks HEAD", head: tip, env: []string{"PRE_COMMIT_FROM_REF=" + first}, wantBase: "v1"},
		{name: "a pull request compares with its merge's first parent", head: merge, env: []string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=pull_request"}, wantBase: "v3"},
		{name: "a push compares with the commit it moved from", head: tip, env: []string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=push", "GITHUB_EVENT_PATH=" + event}, wantBase: "v1"},
		{name: "a hand-started run compares with the newest release", head: tip, env: []string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=workflow_dispatch"}, wantBase: "v2"},
		{name: "a hand-started run compares nothing without release tags", head: tip, env: []string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=workflow_dispatch"}, args: []string{"--spec", "openapi.json"}},
		{name: "a base holding no document compares nothing", head: tip, env: []string{"PRE_COMMIT_FROM_REF=" + empty}},
		{name: "a breaking change fails the run", head: tip, env: []string{"OASDIFF_EXIT=1"}, wantBase: "v3", wantExit: 1},
		{name: "a push in a repo whose pushes release compares with the newest release", head: tip, env: []string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=push", "GITHUB_EVENT_PATH=" + event}, args: []string{"--spec", "openapi.json", "--release-tags", "client/v*", "--compare-pushes-with-release"}, wantBase: "v2"},
		{name: "a hand-started release fails where origin's tags cannot be listed", head: tip, env: append([]string{"GITHUB_ACTIONS=true", "GITHUB_EVENT_NAME=workflow_dispatch"}, unreachableOrigin...), wantExit: 1},
		{name: "a commit deleting the document fails the run", head: tip, deleted: true, wantExit: 1},
		{name: "a merge passes a break that the merged branch already carries", head: tip, merging: "feature", env: []string{"OASDIFF_FAIL_AGAINST=v3"}, wantBase: "v4"},
		{name: "a merge fails where it breaks a reader of each parent", head: tip, merging: "feature", env: []string{"OASDIFF_FAIL_AGAINST=v3 v4"}, wantBase: "v4", wantExit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(strings.Join(tc.env, " "), "=push") {
				if _, err := exec.LookPath("jq"); err != nil {
					t.Skip("jq is not on PATH, and a push's base is read with it")
				}
			}
			git("switch", "-q", "-f", "--detach", tc.head)
			if tc.merging != "" {
				git("merge", "-q", "--no-ff", "--no-commit", tc.merging)
				t.Cleanup(func() { git("merge", "--quit") })
			}
			_ = os.Remove(record)
			spec := filepath.Join(repo, "openapi.json")
			if tc.deleted {
				if err := os.Remove(spec); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(spec, []byte("edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			args := tc.args
			if args == nil {
				args = []string{"--spec", "openapi.json", "--release-tags", "client/v*"}
			}
			cmd := exec.CommandContext(t.Context(), script, args...)
			cmd.Dir = repo
			cmd.Env = append(slices.Clone(baseEnv), tc.env...)
			out, err := cmd.CombinedOutput()
			if code := cmd.ProcessState.ExitCode(); code != tc.wantExit {
				t.Fatalf("exit %d, want %d (%v)\n%s", code, tc.wantExit, err, out)
			}
			got, err := os.ReadFile(record)
			switch {
			case tc.wantBase == "" && err == nil:
				t.Errorf("oasdiff compared against %q; expected no comparison\n%s", got, out)
			case tc.wantBase != "" && string(got) != tc.wantBase:
				t.Errorf("oasdiff compared against %q, want %q\n%s", got, tc.wantBase, out)
			}
		})
	}
}
