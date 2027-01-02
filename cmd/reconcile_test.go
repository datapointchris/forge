package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/datapointchris/goclikit"
	"github.com/datapointchris/goselfupdate/autoupdate"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/runner"
)

// The two nouns are one implementation, and this is what keeps them one.
// cli-design.md asks that two front doors on the same dataset spell everything
// identically; asserting it beats remembering it, because the drift shows up as
// a flag that exists on one verb and not its twin.
func TestBothNounsSpellTheSharedVerbsIdentically(t *testing.T) {
	shared := []string{"check", "plan", "apply", "list"}

	for _, verb := range shared {
		t.Run(verb, func(t *testing.T) {
			fromRepos := findSub(t, repos.command(), verb)
			fromDirs := findSub(t, directories.command(), verb)

			if got, want := flagNames(fromDirs), flagNames(fromRepos); !slices.Equal(got, want) {
				t.Errorf("flags differ:\n  repos:       %v\n  directories: %v", want, got)
			}
			if fromDirs.Args == nil != (fromRepos.Args == nil) {
				t.Errorf("one of the two constrains its arguments and the other does not")
			}
		})
	}
}

// The asymmetry is deliberate and belongs to exactly one noun each: exec sweeps
// repos, and run exists because a directory has neither a git hook nor CI to
// execute its config. ci.md bans `pre-commit run` before a commit, so run must
// not appear under repos.
func TestEachNounKeepsItsOwnVerb(t *testing.T) {
	reposVerbs := subNames(repos.command())
	dirVerbs := subNames(directories.command())

	if !slices.Contains(reposVerbs, "exec") {
		t.Errorf("repos lost exec: %v", reposVerbs)
	}
	if slices.Contains(dirVerbs, "exec") {
		t.Errorf("directories grew exec, which sweeps repos: %v", dirVerbs)
	}
	if slices.Contains(reposVerbs, "run") {
		t.Errorf("repos grew run — a repo's hooks are run by git and CI: %v", reposVerbs)
	}
}

// The regression guard for the whole reason directories are not in the
// registry: nothing that means "repos" may return one.
func TestSelectReposNeverReturnsAMaintainedDirectory(t *testing.T) {
	registry := []config.Repo{
		{Name: "forge", Path: "~/src/forge", Status: "active"},
	}
	maintained := []config.Repo{
		{Name: "claude", Path: "~/.claude"},
	}

	selected := runner.SelectRepos(registry, nil)
	for _, got := range selected {
		for _, dir := range maintained {
			if got.Name == dir.Name {
				t.Errorf("SelectRepos returned the maintained directory %q", got.Name)
			}
		}
	}
	if len(selected) != 1 {
		t.Errorf("SelectRepos returned %d entries, want just the registry's 1", len(selected))
	}
}

// The count is the part a caller can already see, so an error that only reports
// it leaves them with no way to know that one name and no name are both legal
// and mean different scopes. Both nouns' three die-taking verbs are asserted,
// because the factory is what keeps them one and the test is what proves it did.
func TestTooManyDieNamesNamesBothWaysOut(t *testing.T) {
	for _, noun := range []*reconcileNoun{repos, directories} {
		for _, verb := range []string{"check", "plan", "apply"} {
			t.Run(noun.name+" "+verb, func(t *testing.T) {
				cmd := findSub(t, noun.command(), verb)

				err := cmd.Args(cmd, []string{"precommit", "ci"})
				if err == nil {
					t.Fatal("two die names were accepted")
				}
				if !errors.Is(err, goclikit.ErrUsage) {
					t.Errorf("not a usage error, so it exits 1 rather than 2: %v", err)
				}
				for _, want := range []string{"precommit", "ci", "omit it", "forge dies list"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("message does not carry %q: %v", want, err)
					}
				}
			})
		}
	}
}

func TestUnknownDieNameIsAUsageError(t *testing.T) {
	_, err := selectedDies([]string{"nosuchdie"})
	if !errors.Is(err, goclikit.ErrUsage) {
		t.Errorf("not a usage error, so it exits 1 rather than 2: %v", err)
	}
}

// A plan that measured nothing would otherwise exit 1, which a caller reads as
// changes pending, and check would answer the 1 it never gives.
func TestADeclarationThatWillNotLoadExits3AndSaysWhy(t *testing.T) {
	registry := execRegistry(t, "alpha")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	invalid := filepath.Join(t.TempDir(), "versions.json")
	if err := os.WriteFile(invalid, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfgPath = "" })

	for _, declared := range []string{"", invalid} {
		t.Setenv("FORGE_VERSIONS_FILE", declared)
		for _, line := range [][]string{
			{"repos", "check"},
			{"repos", "plan"},
			{"pins", "plan", "alpha", "python:pydantic=2.12.5"},
		} {
			var stderr bytes.Buffer
			if code := exitCode(&stderr, runLine(t, append(line, "-c", registry)...)); code != 3 {
				t.Errorf("%s with versions file %q exits %d, want 3", strings.Join(line, " "), declared, code)
			}
			if !strings.Contains(stderr.String(), "FORGE_VERSIONS_FILE") {
				t.Errorf("%s printed %q, want the reason naming FORGE_VERSIONS_FILE", strings.Join(line, " "), stderr.String())
			}
		}
	}
}

// 1 is the answer for a failing suite or a pending change, so a caller would
// read it as one when no repo was ever looked at.
func TestARegistryThatWillNotLoadExits3OnEveryCommandThatOpensIt(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(func() { cfgPath = "" })
	missing := filepath.Join(t.TempDir(), "repos.json")

	for _, line := range [][]string{
		{"test"},
		{"lint"},
		{"pins", "plan", "alpha", "npm:vite=7.1.11"},
		{"cli", "spec"},
		{"repos", "list"},
		{"repos", "plan"},
		{"directories", "list"},
	} {
		if code := exitCode(io.Discard, runLine(t, append(line, "-c", missing)...)); code != 3 {
			t.Errorf("forge %s with no registry exits %d, want 3", strings.Join(line, " "), code)
		}
	}
}

// A script runs jq '.[]' over a list read, and jq fails on null where the
// command exited 0, so an empty set is an empty array.
func TestAnEmptyListUnderJSONIsAnEmptyArray(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "repos.json")
	if err := os.WriteFile(registry, []byte(`{"owner": "me", "repos": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(func() { cfgPath, repos.asJSON, directories.asJSON = "", false, false })

	for _, noun := range []string{"repos", "directories"} {
		var out bytes.Buffer
		original := os.Args
		os.Args = []string{"forge", noun, "list", "--json", "-c", registry}
		rootCmd.SetOut(&out)
		rootCmd.SetErr(io.Discard)
		err := run(autoupdate.Config{Suppress: true})
		os.Args = original
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		if err != nil {
			t.Fatalf("forge %s list --json: %v", noun, err)
		}
		var rows []config.Repo
		if err := json.Unmarshal(out.Bytes(), &rows); err != nil || rows == nil || len(rows) != 0 {
			t.Errorf("forge %s list --json decoded to %#v (err %v), want an empty array", noun, rows, err)
		}
	}
}

// A command that drops a typo beside a real name reports the real one, and a
// caller reads the typo as passing. Walked from the root, so a command gaining
// -F later is held to the same answer.
func TestANameMatchingNothingExits2OnEveryCommandTakingFilter(t *testing.T) {
	registry := execRegistry(t, "sample")
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	writeDeclaredDirectory(t, configHome)
	t.Cleanup(func() { cfgPath, repos.filterNames, directories.filterNames = "", nil, nil })

	var filtered []*cobra.Command
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd.Flags().Lookup("filter") != nil {
			filtered = append(filtered, cmd)
		}
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)
	if len(filtered) == 0 {
		t.Fatal("no command declares -F")
	}

	for _, cmd := range filtered {
		line := strings.Fields(cmd.CommandPath())[1:]
		line = append(line, "-c", registry, "-F", "sample,no-such-name")
		if cmd.Name() == "exec" {
			line = append(line, "--", "true")
		}
		err := runLine(t, line...)
		var refusal *unmatchedNamesError
		if !errors.Is(err, goclikit.ErrUsage) || !errors.As(err, &refusal) || !slices.Equal(refusal.Missing, []string{"no-such-name"}) {
			t.Errorf("forge %s = %v, want a usage error naming no-such-name alone", strings.Join(line, " "), err)
			continue
		}
		if !slices.Equal(refusal.Valid, []string{"sample"}) {
			t.Errorf("forge %s offers %v, want the one name it takes", strings.Join(line, " "), refusal.Valid)
		}
	}
}

// One die name is the ordinary case and stays legal.
func TestOneDieNameIsAccepted(t *testing.T) {
	cmd := findSub(t, repos.command(), "plan")

	if err := cmd.Args(cmd, []string{"precommit"}); err != nil {
		t.Errorf("one die name was rejected: %v", err)
	}
	if err := cmd.Args(cmd, nil); err != nil {
		t.Errorf("no die name was rejected: %v", err)
	}
}

func findSub(t *testing.T, parent *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, sub := range parent.Commands() {
		if strings.Fields(sub.Use)[0] == name {
			return sub
		}
	}
	t.Fatalf("%s has no %q subcommand", parent.Name(), name)
	return nil
}

func subNames(parent *cobra.Command) []string {
	var names []string
	for _, sub := range parent.Commands() {
		names = append(names, strings.Fields(sub.Use)[0])
	}
	sort.Strings(names)
	return names
}

func flagNames(cmd *cobra.Command) []string {
	var names []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) { names = append(names, f.Name) })
	sort.Strings(names)
	return names
}
