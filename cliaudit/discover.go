package cliaudit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/runner"
)

// Candidate is a repo that ships a CLI, resolved to the binary on PATH.
type Candidate struct {
	Repo   string
	Binary string
	Path   string
}

// Unresolved is a repo that declares a command-line entry point which is not
// installed. Reported rather than dropped: a sweep that silently skips a tool
// reads as "the fleet is clean" when it means "we did not look".
//
// A repo with no declared entry point is not listed — that is a library, a
// config repo, or a webapp without a CLI, and there are far more of those than
// there are tools.
//
// Unreadable marks the other way a declared tool goes unread: its binary is on
// PATH, and it printed no help when the surface was read.
type Unresolved struct {
	Repo       string
	Tried      []string
	Unreadable bool `json:",omitempty"`
}

// Diagnosis is the line a person reads for the repo, naming the step that
// gets its surface read. A binary that printed no help can fail for many
// reasons this cannot tell apart, so that line names the call that was made
// and blames none of them.
func (u Unresolved) Diagnosis() string {
	if u.Unreadable && len(u.Tried) > 0 {
		return fmt.Sprintf("%s: %s is on PATH but printed no help. Run `%s --help` to see why.", u.Repo, u.Tried[0], u.Tried[0])
	}
	return fmt.Sprintf("%s: no %s on PATH. Install %s, or set binary in %s's registry entry to the command it installs.",
		u.Repo, strings.Join(u.Tried, " or "), u.Tried[0], u.Repo)
}

var (
	scriptsRe   = regexp.MustCompile(`(?ms)^\[project\.scripts\]\s*\n(.*?)(?:\n\[|\z)`)
	scriptKeyRe = regexp.MustCompile(`(?m)^\s*["']?([A-Za-z][\w.-]*)["']?\s*=`)
	goBinaryRe  = regexp.MustCompile(`(?m)^\s*(?:binary|project_name):\s*["']?([\w.-]+)["']?`)
)

// Discover resolves the repos an implicit sweep selects to installed binaries:
// the active ones the registry owns, as runner.SelectRepos picks them with no
// names.
//
// Binary names are what each repo declares: the registry's binary, then a
// pyproject.toml [project.scripts] key or a goreleaser binary: in its
// checkout. A repo declaring none ships no command, because the registry
// declares binary on every entry that has one. Its own name is never tried:
// the claude config repo would read Claude Code's binary.
func Discover(repos []config.Repo) (found []Candidate, unresolved []Unresolved) {
	for _, r := range runner.SelectRepos(repos, nil) {
		names := candidateNames(r)
		var hit bool
		for _, n := range names {
			if p, err := exec.LookPath(n); err == nil {
				found = append(found, Candidate{Repo: r.Name, Binary: n, Path: p})
				hit = true
				break
			}
		}
		if !hit && len(names) > 0 {
			unresolved = append(unresolved, Unresolved{Repo: r.Name, Tried: names})
		}
	}
	return found, unresolved
}

// candidateNames is the repo's declared entry points, most specific first. None
// is a repo that ships no command, which separates a library that was never a
// tool from a tool missing here.
func candidateNames(r config.Repo) []string {
	var names []string
	root := expand(r.Path)
	seen := map[string]bool{}
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}

	// An explicit declaration wins: it exists precisely for the repo whose
	// binary name is not readable from any file in it.
	add(r.Binary)
	for _, dir := range componentDirs(r) {
		for _, n := range pyprojectScripts(filepath.Join(root, dir, "pyproject.toml")) {
			add(n)
		}
		for _, f := range []string{".goreleaser.yaml", ".goreleaser.yml"} {
			add(goreleaserBinary(filepath.Join(root, dir, f)))
		}
	}
	return names
}

func componentDirs(r config.Repo) []string {
	dirs := []string{"."}
	if r.Toolchain == nil {
		return dirs
	}
	seen := map[string]bool{".": true}
	for _, c := range r.Toolchain.Components {
		if c.Dir != "" && !seen[c.Dir] {
			seen[c.Dir] = true
			dirs = append(dirs, c.Dir)
		}
	}
	return dirs
}

func pyprojectScripts(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	block := scriptsRe.FindSubmatch(data)
	if block == nil {
		return nil
	}
	var out []string
	for _, m := range scriptKeyRe.FindAllSubmatch(block[1], -1) {
		out = append(out, string(m[1]))
	}
	return out
}

func goreleaserBinary(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if m := goBinaryRe.FindSubmatch(data); m != nil {
		return string(m[1])
	}
	return ""
}

func expand(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
