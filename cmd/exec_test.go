package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/goselfupdate/autoupdate"
)

func execRegistry(t *testing.T, names ...string) string {
	t.Helper()
	var entries []string
	for _, name := range names {
		checkout := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, `{"name": "`+name+`", "path": "`+checkout+`", "status": "active", "owner": "me"}`)
	}
	registry := filepath.Join(t.TempDir(), "repos.json")
	body := `{"owner": "me", "repos": [` + strings.Join(entries, ", ") + `]}`
	if err := os.WriteFile(registry, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return registry
}

// runForge runs one command line and returns what it wrote to stdout.
func runForge(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	original := os.Args
	os.Args = append([]string{"forge"}, args...)
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&bytes.Buffer{})
	t.Cleanup(func() {
		os.Args = original
		cfgPath = ""
		execDryRun = false
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	if err := run(autoupdate.Config{Suppress: true}); err != nil {
		t.Fatalf("forge %s: %v", strings.Join(args, " "), err)
	}
	return out.String()
}

// A tally over many repos reads stdout alone, so a status line or a glyph there
// is a row the tally miscounts.
func TestExecStdoutIsTheCommandsTaggedOutputAlone(t *testing.T) {
	registry := execRegistry(t, "alpha", "beta")
	stdout := runForge(t, "repos", "exec", "-c", registry, "--", "echo", "hi")

	if want := "alpha\thi\nbeta\thi\n"; stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
}

func TestExecExitsNonZeroWhenTheCommandFailsInAnyRepo(t *testing.T) {
	registry := execRegistry(t, "alpha", "beta")
	original := os.Args
	os.Args = []string{"forge", "repos", "exec", "-c", registry, "--", "sh", "-c", `test "$FORGE_REPO_NAME" = alpha`}
	rootCmd.SetErr(&bytes.Buffer{})
	t.Cleanup(func() { os.Args, cfgPath = original, ""; rootCmd.SetErr(nil) })

	if err := run(autoupdate.Config{Suppress: true}); !errors.Is(err, goclikit.ErrReported) {
		t.Errorf("a run where beta failed returned %v, want the reported failure that exits 1", err)
	}
}

// The command's own output would be on stdout too, so the names alone also say
// that it never ran.
func TestExecDryRunListsTheReposOnStdout(t *testing.T) {
	registry := execRegistry(t, "alpha", "beta")
	stdout := runForge(t, "repos", "exec", "-c", registry, "-n", "--", "echo", "hi")

	if stdout != "alpha\nbeta\n" {
		t.Errorf("stdout = %q, want one repo name per line", stdout)
	}
}
