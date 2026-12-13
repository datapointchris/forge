package pins

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/datapointchris/forge/dies"
)

// lockStack is how one ecosystem keeps its pins in a lock: the file to look
// for, what versions of a package it holds, and the tool run that raises them.
type lockStack struct {
	// file is the lock's name, tracked at any depth.
	file string
	// noun names the lock in a sentence about it.
	noun string
	// held reads the version of each copy of the package in the lock.
	held func(w *workspace, rel string) ([]string, error)
	// raise runs the tool in the lock's directory. raising lists the copies on
	// the version's release line that sit below it.
	raise func(w *workspace, dir string, raising []string) error
}

// bumpLocks finds every lock of one ecosystem that holds the package and raises
// it there.
//
// Where a lock holds several copies, only those on the version's release line
// move: npm nests a copy per major, and Cargo keeps one per semver-compatible
// line. A copy on another line is another pin, and a version from its own
// line's fix is what would move it. Where a lock holds one copy, that copy is
// the pin, whatever its line.
func bumpLocks(stack lockStack) func(*workspace) error {
	return func(w *workspace) error {
		locks, err := w.tracked(stack.file)
		if err != nil {
			return err
		}
		for _, rel := range locks {
			held, err := stack.held(w, rel)
			if err != nil {
				w.refuse(rel, 0, err.Error())
				continue
			}
			if len(held) == 0 {
				continue
			}
			site := Site{Path: rel, Before: strings.Join(held, ", ")}
			onLine, offLine := splitByLine(held, w.pin.Version)
			if len(offLine) > 0 {
				site.Left = strings.Join(offLine, ", ") + " on another release line"
			}
			if len(onLine) == 0 {
				site.After = site.Before
				w.site(site)
				w.refuse(rel, 0, fmt.Sprintf("no copy of %s in %s sits on %s's release line; it holds %s", w.pin.Name, stack.noun, w.pin.Version, site.Before))
				continue
			}
			var raising []string
			for _, version := range onLine {
				if !reaches(version, w.pin.Version) {
					raising = append(raising, version)
				}
			}
			if len(raising) == 0 {
				site.After = site.Before
				w.site(site)
				continue
			}
			if err := stack.raise(w, path.Dir(rel), raising); err != nil {
				w.site(site)
				w.refuse(rel, 0, err.Error())
				continue
			}
			after, err := stack.held(w, rel)
			if err != nil {
				return err
			}
			site.After = strings.Join(after, ", ")
			w.site(site)
			if short := below(after, w.pin.Version, len(held) > 1); len(short) > 0 {
				w.refuse(rel, 0, fmt.Sprintf("%s still holds %s %s after the bump, below %s", stack.noun, w.pin.Name, strings.Join(short, ", "), w.pin.Version))
			}
		}
		if len(w.result.Sites) == 0 && len(w.result.Refusals) == 0 {
			w.refuse("", 0, fmt.Sprintf("no %s in %s holds %s", stack.noun, w.repo.Name, w.pin.Name))
		}
		return nil
	}
}

// splitByLine sorts held into the copies on the wanted release line and the rest.
// A single copy is always on the line, because it is the pin.
func splitByLine(held []string, want string) (on, off []string) {
	if len(held) == 1 {
		return held, nil
	}
	for _, version := range held {
		if sameLine(version, want) {
			on = append(on, version)
		} else {
			off = append(off, version)
		}
	}
	return on, off
}

// below is each copy on the wanted line that sits below want after a bump.
func below(after []string, want string, several bool) []string {
	var short []string
	for _, version := range after {
		if several && !sameLine(version, want) {
			continue
		}
		if !reaches(version, want) {
			short = append(short, version)
		}
	}
	return short
}

// --- python: uv.lock ---

var pythonLock = lockStack{
	file:  "uv.lock",
	noun:  "uv.lock",
	held:  func(w *workspace, rel string) ([]string, error) { return tomlLockVersions(w, rel, normalizePython) },
	raise: raisePython,
}

// raisePython writes the lock with the uv release the uv-pre-commit hook pins,
// never the uv on PATH. uv takes `name==version` as a requirement, so a version
// the project's own constraints exclude fails with uv's account of why.
func raisePython(w *workspace, dir string, _ []string) error {
	if w.opts.UVVersion == "" {
		return errors.New("the toolchain declaration pins no pre-commit hook for uv, so uv.lock has no release to be written with")
	}
	return w.run(dir, "uvx", "uv@"+w.opts.UVVersion, "lock", "--upgrade-package", w.pin.Name+"=="+w.pin.Version)
}

var pythonNameRE = regexp.MustCompile(`[-_.]+`)

// normalizePython is a distribution name as PEP 503 compares it, which is how
// uv.lock spells it.
func normalizePython(name string) string {
	return strings.ToLower(pythonNameRE.ReplaceAllString(name, "-"))
}

// tomlLockVersions reads each `[[package]]` entry's version for one name, from
// a lock in the shape uv.lock and Cargo.lock share: the table header on its own
// line, then `name = "..."` and `version = "..."` lines.
func tomlLockVersions(w *workspace, rel string, normalize func(string) string) ([]string, error) {
	body, err := os.ReadFile(w.path(rel))
	if err != nil {
		return nil, err
	}
	want := normalize(w.pin.Name)
	var held []string
	inPackage, matched := false, false
	for _, line := range strings.Split(string(body), "\n") {
		switch {
		case strings.HasPrefix(line, "["):
			inPackage, matched = line == "[[package]]", false
		case inPackage && strings.HasPrefix(line, "name = "):
			matched = normalize(unquoteTOML(line)) == want
		case inPackage && matched && strings.HasPrefix(line, "version = "):
			held = append(held, unquoteTOML(line))
		}
	}
	return held, nil
}

func unquoteTOML(line string) string {
	_, value, _ := strings.Cut(line, "=")
	return strings.Trim(strings.TrimSpace(value), `"`)
}

// --- cargo: Cargo.lock ---

var cargoLock = lockStack{
	file:  "Cargo.lock",
	noun:  "Cargo.lock",
	held:  func(w *workspace, rel string) ([]string, error) { return tomlLockVersions(w, rel, strings.TrimSpace) },
	raise: raiseCargo,
}

// raiseCargo moves each copy on the version's line. `name@held` names one copy
// where the lock holds several, which a bare name cannot.
func raiseCargo(w *workspace, dir string, raising []string) error {
	for _, held := range raising {
		if err := w.run(dir, "cargo", "update", "--precise", w.pin.Version, w.pin.Name+"@"+held); err != nil {
			return err
		}
	}
	return nil
}

// --- go: go.mod ---

var goModule = lockStack{
	file:  "go.mod",
	noun:  "go.mod",
	held:  goRequired,
	raise: raiseGo,
}

var goRequireRE = regexp.MustCompile(`^\s*(?:require\s+)?(\S+)\s+(v\S+)`)

// goRequired is the version go.mod requires the module at, from a single-line
// require or a require block.
func goRequired(w *workspace, rel string) ([]string, error) {
	body, err := os.ReadFile(w.path(rel))
	if err != nil {
		return nil, err
	}
	inBlock := false
	for _, line := range strings.Split(string(body), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "require ("):
			inBlock = true
			continue
		case inBlock && trimmed == ")":
			inBlock = false
			continue
		case !inBlock && !strings.HasPrefix(trimmed, "require "):
			continue
		}
		if m := goRequireRE.FindStringSubmatch(trimmed); len(m) == 3 && m[1] == w.pin.Name {
			return []string{m[2]}, nil
		}
	}
	return nil, nil
}

// raiseGo runs `go get` and `go mod tidy`, and refuses a bump that moved the
// `go` or `toolchain` line. The gomod die sets both from the declaration's
// languages.go, so its next apply would put either back under the new
// requirement.
func raiseGo(w *workspace, dir string, _ []string) error {
	gomod := w.path(dir, "go.mod")
	before, err := os.ReadFile(gomod)
	if err != nil {
		return err
	}
	if err := w.run(dir, "go", "get", w.pin.Name+"@"+w.pin.Version); err != nil {
		return err
	}
	if err := w.run(dir, "go", "mod", "tidy"); err != nil {
		return err
	}
	after, err := os.ReadFile(gomod)
	if err != nil {
		return err
	}
	wasGo, wasToolchain := dies.GoModDirectives(string(before))
	nowGo, nowToolchain := dies.GoModDirectives(string(after))
	if wasGo != nowGo || wasToolchain != nowToolchain {
		return fmt.Errorf("%s %s moves go.mod from go %s, toolchain %s to go %s, toolchain %s, and the gomod die sets those lines from the declaration's languages.go; raise languages.go first",
			w.pin.Name, w.pin.Version, orNone(wasGo), orNone(wasToolchain), orNone(nowGo), orNone(nowToolchain))
	}
	return nil
}

func orNone(version string) string {
	if version == "" {
		return "none"
	}
	return version
}

// --- npm: package-lock.json ---

var npmLock = lockStack{
	file:  "package-lock.json",
	noun:  "package-lock.json",
	held:  npmCopies,
	raise: raiseNpm,
}

type npmLockFile struct {
	Packages map[string]struct {
		Version string `json:"version"`
		Link    bool   `json:"link"`
	} `json:"packages"`
}

// npmCopies is the version of each installed copy of the package, in order.
func npmCopies(w *workspace, rel string) ([]string, error) {
	copies, err := npmCopiesByPath(w, rel)
	if err != nil {
		return nil, err
	}
	return sortedVersions(copies), nil
}

// npmCopiesByPath maps each installed copy of the package to its version, by
// its path in the lock: every entry under `packages` whose path ends in
// node_modules/<name>. A workspace link is not a copy.
func npmCopiesByPath(w *workspace, rel string) (map[string]string, error) {
	body, err := os.ReadFile(w.path(rel))
	if err != nil {
		return nil, err
	}
	var lock npmLockFile
	if err := json.Unmarshal(body, &lock); err != nil {
		return nil, fmt.Errorf("reading %s: %w", rel, err)
	}
	copies := map[string]string{}
	for key, entry := range lock.Packages {
		if strings.HasSuffix(key, "node_modules/"+w.pin.Name) && !entry.Link && entry.Version != "" {
			copies[key] = entry.Version
		}
	}
	return copies, nil
}

func sortedVersions(copies map[string]string) []string {
	held := slices.Collect(maps.Values(copies))
	slices.SortFunc(held, func(a, b string) int { c, _ := compareVersions(a, b); return c })
	return held
}

var npmFlags = []string{"--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"}

// raiseNpm installs a direct dependency at the version, keeping its spec's
// prefix. A transitive one takes `npm update` first, which keeps package.json
// as it is. npm update takes no version and moves each copy to the newest
// release its parent's range admits. So its result stands only where every
// copy the bump moves landed on the version exactly, and every other copy
// stayed. Otherwise the package gains an `overrides` entry, which writes the
// version exactly, and package.json gains no dependency it never declared.
func raiseNpm(w *workspace, dir string, _ []string) error {
	manifest, lock := path.Join(dir, "package.json"), path.Join(dir, "package-lock.json")
	spec, direct, err := npmDirectSpec(w.path(manifest), w.pin.Name)
	if err != nil {
		return err
	}
	if direct {
		args := append([]string{"npm", "install"}, npmFlags...)
		args = append(args, npmSavePrefix(spec)...)
		return w.run(dir, append(args, w.pin.Name+"@"+w.pin.Version)...)
	}

	before, err := npmCopiesByPath(w, lock)
	if err != nil {
		return err
	}
	if err := w.run(dir, append(append([]string{"npm", "update"}, npmFlags...), w.pin.Name)...); err != nil {
		return err
	}
	updated, err := npmCopiesByPath(w, lock)
	if err != nil {
		return err
	}
	if npmMovedExactly(before, updated, w.pin.Version) {
		return nil
	}

	// An override sets every copy, so it may not move one on another line or
	// one already past the version.
	several := len(before) > 1
	for _, version := range before {
		if !reaches(w.pin.Version, version) || (several && !sameLine(version, w.pin.Version)) {
			return fmt.Errorf("npm update gives %s %s where %s was asked, and an override would set every copy to %s while the lock holds %s; set a scoped override by hand",
				w.pin.Name, strings.Join(sortedVersions(updated), ", "), w.pin.Version, w.pin.Version, strings.Join(sortedVersions(before), ", "))
		}
	}
	if err := w.restore(lock, manifest); err != nil {
		return err
	}
	if err := w.run(dir, "npm", "pkg", "set", "overrides["+w.pin.Name+"]="+w.pin.Version); err != nil {
		return err
	}
	if err := w.run(dir, append([]string{"npm", "install"}, npmFlags...)...); err != nil {
		return err
	}
	overridden, err := npmCopiesByPath(w, lock)
	if err != nil {
		return err
	}
	if !npmMovedExactly(before, overridden, w.pin.Version) {
		return fmt.Errorf("the override gives %s %s where %s was asked", w.pin.Name, strings.Join(sortedVersions(overridden), ", "), w.pin.Version)
	}
	return nil
}

// npmMovedExactly says whether after holds want at each copy the bump moves,
// and its old version at every other copy. A copy at a path new to the lock
// is one npm moved, so it holds want.
func npmMovedExactly(before, after map[string]string, want string) bool {
	several := len(before) > 1
	for key, version := range after {
		expected := want
		if was, held := before[key]; held && !npmMoves(was, want, several) {
			expected = was
		}
		if version != expected {
			return false
		}
	}
	return true
}

// npmMoves says whether the bump moves a copy: one on the version's release
// line, or the only copy, that sits below the version.
func npmMoves(version, want string, several bool) bool {
	return (!several || sameLine(version, want)) && !reaches(version, want)
}

// npmDirectSpec is the package's spec in package.json, and whether the package
// declares it there at all.
func npmDirectSpec(manifest, name string) (string, bool, error) {
	body, err := os.ReadFile(manifest)
	if err != nil {
		return "", false, err
	}
	var sections struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(body, &sections); err != nil {
		return "", false, fmt.Errorf("reading %s: %w", manifest, err)
	}
	for _, deps := range []map[string]string{sections.Dependencies, sections.DevDependencies, sections.OptionalDependencies} {
		if spec, ok := deps[name]; ok {
			return spec, true, nil
		}
	}
	return "", false, nil
}

// npmSavePrefix keeps the spec's own prefix, because npm writes a caret by
// default and would turn an exact or tilde spec into a wider one.
func npmSavePrefix(spec string) []string {
	switch {
	case strings.HasPrefix(spec, "~"):
		return []string{"--save-prefix=~"}
	case spec != "" && spec[0] >= '0' && spec[0] <= '9':
		return []string{"--save-exact"}
	default:
		return nil
	}
}

// --- versions ---

var versionPartsRE = regexp.MustCompile(`^[vV]?(\d+(?:\.\d+)*)(.*)$`)

// parseVersion is the dotted numbers at the front of a version, after an
// optional v, and whatever follows them. Build metadata after a + is dropped.
func parseVersion(version string) ([]int, string, bool) {
	version, _, _ = strings.Cut(version, "+")
	m := versionPartsRE.FindStringSubmatch(version)
	if m == nil {
		return nil, "", false
	}
	var parts []int
	for _, field := range strings.Split(m[1], ".") {
		n, err := strconv.Atoi(field)
		if err != nil {
			return nil, "", false
		}
		parts = append(parts, n)
	}
	return parts, m[2], true
}

// compareVersions orders two versions by their numbers, part by part, with a
// missing part read as zero. Where the numbers tie, a version with a suffix is
// a pre-release of them and sorts first, except a post-release, which sorts
// after. ok is false where either has no number to read.
func compareVersions(a, b string) (int, bool) {
	pa, sa, okA := parseVersion(a)
	pb, sb, okB := parseVersion(b)
	if !okA || !okB {
		return 0, false
	}
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			return compareInts(x, y), true
		}
	}
	return compareInts(suffixRank(sa), suffixRank(sb)), true
}

func suffixRank(suffix string) int {
	switch {
	case suffix == "":
		return 0
	case strings.Contains(strings.ToLower(suffix), "post"):
		return 1
	default:
		return -1
	}
}

func compareInts(x, y int) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	default:
		return 0
	}
}

// reaches says whether have is want or later. A version with no number to read
// is not, so the tool runs and writes what was asked.
func reaches(have, want string) bool {
	c, ok := compareVersions(have, want)
	return ok && c >= 0
}

// releaseLine is a version's numbers up to its first that is not zero, which
// is what stays fixed under a caret range in npm and Cargo. 1.4.2 is on line 1, and
// 0.3.1 on line 0.3.
func releaseLine(version string) ([]int, bool) {
	parts, _, ok := parseVersion(version)
	if !ok {
		return nil, false
	}
	for i, n := range parts {
		if n != 0 {
			return parts[:i+1], true
		}
	}
	return parts, true
}

// sameLine says whether two versions share a release line. Two versions either
// of which has no number to read do not.
func sameLine(a, b string) bool {
	la, okA := releaseLine(a)
	lb, okB := releaseLine(b)
	return okA && okB && slices.Equal(la, lb)
}
