package toolchain

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// File is the manifest path relative to the directory Load reads.
const File = "toolchain.yml"

// Pin is what a block writes where a version belongs. Every version a generated
// file carries comes from the versions file, so a block names none of its own.
// A pin the versions file does not fill survives rendering, and Unpinned names
// it so the generator can refuse the file rather than ship the placeholder.
const Pin = "{{pin}}"

// StampPrefix opens the first line of every file forge generates from the
// declaration, and the declaration's stamp version follows it. A file at a
// generated path without it is hand-written, which is what keeps forge from
// overwriting one.
const StampPrefix = "# forge-toolchain: "

// StampLine is the 1-based line of a generated file that carries the stamp.
const StampLine = 1

// Stamp is the first line of a file generated from this declaration.
func (t *Toolchain) Stamp() string {
	return StampFor(t.Version)
}

// StampFor is the first line of a file generated at stamp version.
func StampFor(version int) string {
	return StampPrefix + strconv.Itoa(version)
}

var (
	repoLineRE = regexp.MustCompile(`^(\s*-\s*repo:\s*)(\S+)\s*$`)
	// A rev and any comment after it, so a `# frozen:` line forge wrote is
	// read again on the next run, and a moved pin rewrites it.
	revLineRE     = regexp.MustCompile(`^(\s*rev:\s*)(\S+)(?:\s+#.*)?\s*$`)
	usesLineRE    = regexp.MustCompile(`^(\s*-?\s*uses:\s*)([A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+)@\S+(.*)$`)
	goInstallRE   = regexp.MustCompile(`^(.*go install\s+)(\S+?)@\S+(.*)$`)
	runtimeLineRE = regexp.MustCompile(`^(\s*)([a-z]+)-version:\s*\S+\s*$`)
	// The name may hold underscores (bats_support), so the greedy class has to
	// include one and let backtracking find the final `_version`. Without that a
	// multi-word tool silently never matches, and ships whatever version the
	// block happens to name — the exact drift the manifest exists to prevent.
	binaryLineRE = regexp.MustCompile(`^(\s*)([a-z0-9_]+)_(version|sha256_arm64|sha256|commit)="\S+"\s*$`)
	sha256RE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	uvxLineRE    = regexp.MustCompile(`^(.*\buvx\s+)([a-z0-9-]+)@(\S+)(.*)$`)
	// uvx naming the interpreter its tool runs on.
	uvxPythonRE = regexp.MustCompile(`^(.*\buvx\s+--python\s+)(\S+)(.*)$`)
	// uvx naming the date its tool's dependencies resolve at, and the tool.
	uvxDatedRE = regexp.MustCompile(`^(.*\buvx\s+(?:--python\s+\S+\s+)?--exclude-newer\s+)(\S+)(\s+)([a-z0-9-]+)@(\S+)(.*)$`)
	// One release of a Python package, never a range or a `latest`.
	pythonReleaseRE = regexp.MustCompile(`^\d+(\.\d+)+$`)
	// A YAML list item naming a Go module at a version, which is how a
	// `language: golang` hook's additional_dependencies spells what it installs.
	dependencyLineRE = regexp.MustCompile(`^(\s*-\s+)([A-Za-z0-9._~/-]+)@(\S+)\s*$`)
	// A quoted list item naming an npm package at a version, which is how a
	// `language: node` hook's additional_dependencies spells one. YAML reads a
	// bare leading @ as reserved, so a scoped package is always quoted.
	packageLineRE = regexp.MustCompile(`^(\s*-\s+)"((?:@[a-z0-9._~-]+/)?[a-z0-9._~-]+)@([^"\s]+)"\s*$`)
	// A full commit id, which is a stronger pin than any tag the manifest names.
	commitRefRE = regexp.MustCompile(`@[0-9a-f]{40}\b`)
	commitRE    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// One release, never a major that moves: the comment beside a commit says
	// which code it is, and `v7` says only which line of releases. A fourth
	// number is a packaging release, as shellcheck-py's v0.10.0.1 wraps
	// shellcheck 0.10.0.
	exactTagRE = regexp.MustCompile(`^v?\d+\.\d+\.\d+(\.\d+)*([-+][0-9A-Za-z.-]+)?$`)
	// A comment after a `uses:` ref whose first segment is a release and nothing
	// else, as in `# v1.2.3` or `# tag=v6`, and the comment after it. Any other
	// note is the author's, and is kept whole rather than spliced onto the new
	// release.
	releaseCommentRE = regexp.MustCompile(`^\s*#\s*(?:tag=)?(?:v\d+(?:\.\d+)*|\d+(?:\.\d+)+)(?:[-+][0-9A-Za-z.-]+)?\s*(#.*)?$`)
	// A workflow step opens with a list item, and its `with:` holds the inputs.
	stepStartRE = regexp.MustCompile(`^\s*-\s`)
	withLineRE  = regexp.MustCompile(`^(\s*)with:\s*$`)
	inputLineRE = regexp.MustCompile(`^(\s*)([A-Za-z0-9_-]+):\s*(\S.*?)\s*$`)
)

// firstPartyOwner owns the actions GitHub publishes. Those stay on tags: a
// commit pin there is a hand-updated hash on a first-party tool for no gain.
const firstPartyOwner = "actions"

// fleetOwner publishes the fleet's own pre-commit repos and shared workflows,
// and those stay on tags as GitHub's actions do.
const fleetOwner = "datapointchris"

// frozenComment is the spelling `pre-commit autoupdate --freeze` writes.
const frozenComment = "  # frozen: "

// hookPinnedTools maps a tool forge runs outside its hook to the pre-commit repo
// whose rev pins it: a uvx line in a workflow, a Python repo's dev dependency,
// the uv that writes a lock. Each takes the hook's release rather than a
// version of its own, so none can disagree with the hook: a second entry could
// drift, and a derived one cannot.
//
// StyLua's entry is the npm package of its release binary, which the lua block
// installs in place of the repo's own hook. The repo's rev stays the one place
// that release is declared.
var hookPinnedTools = map[string]string{
	"ruff":                      "https://github.com/astral-sh/ruff-pre-commit",
	"uv":                        "https://github.com/astral-sh/uv-pre-commit",
	"@johnnymorganz/stylua-bin": "https://github.com/JohnnyMorganz/StyLua",
}

// releaseInput is the input an action takes naming the release of the tool it
// downloads, and the binary that release resolves as.
type releaseInput struct{ input, binary string }

// downloadingActions maps an action that downloads its tool when it runs to
// the input naming that tool's release. A commit fixes the action's code and
// nothing it downloads: left empty, setup-uv installs the newest uv,
// setup-terraform the newest terraform, and setup-opentofu the newest tofu.
var downloadingActions = map[string]releaseInput{
	"astral-sh/setup-uv":        {input: "version", binary: "uv"},
	"hashicorp/setup-terraform": {input: "terraform_version", binary: "terraform"},
	"opentofu/setup-opentofu":   {input: "tofu_version", binary: "tofu"},
}

// Toolchain is the manifest of pinned tool versions shared by every generated
// config. Blocks carry Pin where a version goes, so a version is declared in
// exactly one place.
type Toolchain struct {
	Version int    `yaml:"version"`
	Hooks   []Hook `yaml:"hooks"`
	// Actions pins GitHub Actions used by generated CI workflows, so an action
	// version is declared in the same place as a pre-commit hook version.
	Actions []Action `yaml:"actions"`
	// Tools pins Go modules installed as CLIs. Generated CI installs each with
	// `go install`, and a `language: golang` hook installs the same version from
	// its additional_dependencies.
	Tools []Tool `yaml:"tools"`
	// PythonTools pins the PyPI tools generated CI runs with uvx.
	PythonTools []PythonTool `yaml:"python_tools"`
	// Runtimes pins language runtimes generated CI sets up.
	Runtimes []Runtime `yaml:"runtimes"`
	// Binaries pins tools generated CI downloads from a release, for tools with
	// no module ecosystem to install from. Without this they would resolve to
	// whatever the runner image happens to ship, which is the floating-version
	// problem the rest of this manifest exists to prevent.
	Binaries []Binary `yaml:"binaries"`
	// Schemas pins the schema catalogs a check reads. A catalog read at a branch
	// moves under the check, so a manifest that passed yesterday fails today with
	// nothing in the repo changed.
	Schemas []Schema `yaml:"schemas"`
	// HostedRunner is the GitHub-hosted image a public repo's workflows run on,
	// named by the label for one image release. `ubuntu-latest` moves to a new
	// release on GitHub's schedule, so a job that passed the day before can
	// fail with nothing in the repo changed.
	HostedRunner string `yaml:"hosted_runner"`
	// MacOSRunner is the GitHub-hosted macOS image a swift component's job
	// runs on, named by the label for one Xcode major, such as xcode-27. It is
	// empty where the declaration pins none, and a swift component is refused
	// there.
	MacOSRunner string `yaml:"macos_runner"`
	// SelfHostedLabels is every label a self-hosted runner set may carry and a
	// job may ask for, read from the vocabulary file that the declaration's
	// runners.self_hosted_labels names. A private repo's lint config declares
	// each one, so a hand-written job asking for one passes jactionlint's strict
	// labels. It is empty where the declaration names no vocabulary.
	SelfHostedLabels []string `yaml:"self_hosted_labels"`
	// Languages holds each language's floor and, where the language separates
	// them, the toolchain its builds use. Populated only by LoadFile. The YAML
	// test fixture Load reads carries runtimes alone, so a consumer must treat an
	// absent entry as "not declared" rather than as zero.
	Languages map[string]Language `yaml:"-"`
}

// Binary is a released executable pinned to a version, and to the bytes that
// version served when it was pinned. A release asset or a tag can be replaced
// afterward, so CI checks a download against Sha256 and a clone against Commit.
type Binary struct {
	Name    string `yaml:"name" json:"name"`
	Version string `yaml:"version" json:"version"`
	// Sha256 is the digest of the x86_64 release asset CI downloads.
	Sha256 string `yaml:"sha256" json:"sha256"`
	// Sha256Arm64 is the digest of the arm64 release asset, which a step
	// downloads where the runner's architecture is ARM64.
	Sha256Arm64 string `yaml:"sha256_arm64" json:"sha256_arm64"`
	// Commit is the commit the version's tag points at, for a tool CI clones.
	Commit string `yaml:"commit" json:"commit"`
}

// Schema is a catalog of schemas pinned to the commit it is read at. Version is
// the release it is read for, where the catalog holds one set per release, as
// kubeconform's catalog of core kinds holds one per Kubernetes release.
type Schema struct {
	Name    string `yaml:"name" json:"name"`
	Version string `yaml:"version" json:"version"`
	Commit  string `yaml:"commit" json:"commit"`
}

// Runtime is a language runtime pinned to a version.
type Runtime struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

// Tool is a Go module installed as a CLI, pinned to a version.
type Tool struct {
	Module  string `yaml:"module" json:"module"`
	Version string `yaml:"version" json:"version"`
}

// PythonTool is a PyPI tool pinned to a version, and to the newest upload its
// dependencies may resolve to. The version alone fixes no dependency: uvx
// resolves the tool's ranges afresh on every runner.
type PythonTool struct {
	Name    string `yaml:"name" json:"name"`
	Version string `yaml:"version" json:"version"`
	// ExcludeNewer is a UTC instant, and uv ignores every file uploaded after it.
	ExcludeNewer string `yaml:"exclude_newer" json:"exclude_newer"`
}

// Hook is a pre-commit repo pinned to a rev.
type Hook struct {
	Repo string `yaml:"repo" json:"repo"`
	Rev  string `yaml:"rev" json:"rev"`
	// Sha is the commit Rev tags, and a third-party hook runs at it, for the
	// reason Action.Sha gives. The hooks run on runners that hold release
	// credentials.
	Sha string `yaml:"sha" json:"sha"`
}

// firstParty reports whether the fleet publishes the hook repo itself.
func (h Hook) firstParty() bool {
	host, path, _ := strings.Cut(strings.TrimPrefix(h.Repo, "https://"), "/")
	owner, _, _ := strings.Cut(path, "/")
	return host == "github.com" && owner == fleetOwner
}

// configRev is what a config's `rev:` holds: the commit with its tag beside
// it, or the tag where no commit is declared.
func (h Hook) configRev() string {
	if h.Sha == "" {
		return h.Rev
	}
	return h.Sha + frozenComment + h.Rev
}

// refuseUnpinnedHooks rejects a third-party hook declared without the commit
// its tag points at, and a commit that is not a full id or whose tag names no
// single release.
func (t *Toolchain) refuseUnpinnedHooks() error {
	for _, hook := range t.Hooks {
		if hook.Sha == "" {
			if !hook.firstParty() {
				return fmt.Errorf("hooks pins %s by tag alone, and a third-party tag can be moved after review — "+
					"set rev to an exact release such as v1.2.3, and sha to the commit it tags, "+
					"which `git ls-remote %s 'refs/tags/<release>^{}' 'refs/tags/<release>'` prints, "+
					"on the ^{} line where there is one", hook.Repo, hook.Repo)
			}
			continue
		}
		if !commitRE.MatchString(hook.Sha) {
			return fmt.Errorf("hooks pins %s to sha %q, which is not a full 40-character commit id", hook.Repo, hook.Sha)
		}
		if !exactTagRE.MatchString(hook.Rev) {
			return fmt.Errorf("hooks pins %s to a commit beside rev %s, which names no single release — use the exact tag the commit carries, such as v1.2.3", hook.Repo, hook.Rev)
		}
	}
	return nil
}

// Action is a GitHub Action pinned to a version ref.
type Action struct {
	Uses    string `yaml:"uses" json:"uses"`
	Version string `yaml:"version" json:"version"`
	// Sha is the commit Version tags, and a third-party action is used by it.
	// Whoever owns a tag can move it to other code after review, and a commit
	// cannot move. Version stays beside it as a comment, which is what makes the
	// commit reviewable.
	Sha string `yaml:"sha" json:"sha"`
}

// firstParty reports whether GitHub or the fleet publishes the action itself.
func (a Action) firstParty() bool {
	owner, _, _ := strings.Cut(a.Uses, "/")
	return owner == firstPartyOwner || owner == fleetOwner
}

// repo is the GitHub repository holding the action, without the path an
// action inside a subdirectory adds.
func (a Action) repo() string {
	parts := strings.SplitN(a.Uses, "/", 3)
	return strings.Join(parts[:min(2, len(parts))], "/")
}

// refuseUnpinnedActions rejects a third-party action declared without the
// commit its tag points at, and a commit that is not a full id or whose tag
// names no single release.
func (t *Toolchain) refuseUnpinnedActions() error {
	for _, action := range t.Actions {
		if action.Sha == "" {
			if !action.firstParty() {
				return fmt.Errorf("actions pins %s by tag alone, and a third-party tag can be moved after review — "+
					"set version to an exact release such as v1.2.3, and sha to the commit it tags, "+
					"which `git ls-remote https://github.com/%s 'refs/tags/<release>^{}' 'refs/tags/<release>'` prints, "+
					"on the ^{} line where there is one", action.Uses, action.repo())
			}
			continue
		}
		if !commitRE.MatchString(action.Sha) {
			return fmt.Errorf("actions pins %s to sha %q, which is not a full 40-character commit id", action.Uses, action.Sha)
		}
		if !exactTagRE.MatchString(action.Version) {
			return fmt.Errorf("actions pins %s to a commit beside version %s, which names no single release — use the exact tag the commit carries, such as v1.2.3", action.Uses, action.Version)
		}
	}
	return nil
}

// Load reads a manifest in the YAML shape the test fixture uses. Every command
// reads the versions file through LoadFile instead.
func Load(assetsFS fs.FS) (*Toolchain, error) {
	data, err := fs.ReadFile(assetsFS, File)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", File, err)
	}

	var manifest Toolchain
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", File, err)
	}
	if manifest.Version < 1 {
		return nil, fmt.Errorf("%s: version must be >= 1, got %d", File, manifest.Version)
	}
	if err := manifest.refuseUnusablePins("hosted_runner", "macos_runner"); err != nil {
		return nil, fmt.Errorf("%s: %w", File, err)
	}
	return &manifest, nil
}

// refuseUnusablePins is every refusal both loaders apply to a manifest once it is
// read. runnerField and macOSField are where the loader's file spells the
// hosted runner and the macOS runner, which a refused runner's error names.
func (t *Toolchain) refuseUnusablePins(runnerField, macOSField string) error {
	if err := t.refuseDerivedBinaries(); err != nil {
		return err
	}
	if err := t.refuseFloatingSchemas(); err != nil {
		return err
	}
	if err := t.refuseFloatingPythonTools(); err != nil {
		return err
	}
	if err := t.refuseFloatingRunner(); err != nil {
		return fmt.Errorf("%s: %w", runnerField, err)
	}
	if t.MacOSRunner != "" && !pinnedXcodeImageRE.MatchString(t.MacOSRunner) {
		return fmt.Errorf("%s: must name one Xcode image such as xcode-27, got %q", macOSField, t.MacOSRunner)
	}
	if err := t.refuseUnpinnedActions(); err != nil {
		return err
	}
	return t.refuseUnpinnedHooks()
}

// refuseFloatingRunner rejects a hosted runner that is not one image release.
// Empty would write a bare runs-on, and `ubuntu-latest` is the floating label
// the pin exists to replace.
func (t *Toolchain) refuseFloatingRunner() error {
	if !pinnedImageRE.MatchString(t.HostedRunner) {
		return fmt.Errorf("must name one Ubuntu image release such as ubuntu-26.04, got %q", t.HostedRunner)
	}
	return nil
}

// refuseDerivedBinaries rejects a binaries entry for a tool whose CI version
// comes from its hook's pin. The entry would be a second copy of that version,
// and ApplyBinaryVersions would never read it. It also rejects a sha256 or a
// commit that is not one, which CI would otherwise discover as a failed check.
func (t *Toolchain) refuseDerivedBinaries() error {
	for _, binary := range t.Binaries {
		if repo, derived := hookPinnedTools[binary.Name]; derived {
			return fmt.Errorf("binaries pins %s, whose CI version is the release its hook pin %s wraps — remove the binaries entry", binary.Name, repo)
		}
		for field, digest := range map[string]string{"sha256": binary.Sha256, "sha256_arm64": binary.Sha256Arm64} {
			if digest != "" && !sha256RE.MatchString(digest) {
				return fmt.Errorf("binaries pins %s to %s %q, which is not 64 lowercase hex digits", binary.Name, field, digest)
			}
		}
		if binary.Commit != "" && !commitRE.MatchString(binary.Commit) {
			return fmt.Errorf("binaries pins %s to commit %q, which is not a full 40-character commit id", binary.Name, binary.Commit)
		}
	}
	return nil
}

// refuseFloatingSchemas rejects a schema catalog not fixed to one commit, since
// a branch or a short id is not a pin a check can be held to.
func (t *Toolchain) refuseFloatingSchemas() error {
	for _, schema := range t.Schemas {
		if !commitRE.MatchString(schema.Commit) {
			return fmt.Errorf("schemas pins %s to commit %q, which is not a full 40-character commit id", schema.Name, schema.Commit)
		}
	}
	return nil
}

// refuseFloatingPythonTools rejects a Python tool pinned to anything but one
// release at one instant. uv also reads a span such as `7 days`, which moves.
func (t *Toolchain) refuseFloatingPythonTools() error {
	for _, tool := range t.PythonTools {
		if !pythonReleaseRE.MatchString(tool.Version) {
			return fmt.Errorf("python_tools pins %s to version %q, which is not one release such as 4.7.0", tool.Name, tool.Version)
		}
		if _, err := time.Parse(time.RFC3339, tool.ExcludeNewer); err != nil {
			return fmt.Errorf("python_tools pins %s to exclude_newer %q, which is not an instant such as 2026-12-08T00:00:00Z", tool.Name, tool.ExcludeNewer)
		}
	}
	return nil
}

// Unpinned names each Pin that survived rendering, once each, in the order
// content first uses it. A hook's rev is named by its repo. Any other line is
// named by what it pins: the module, package or action before `@{{pin}}`, or
// the variable before `="{{pin}}"`. A line of neither shape is named whole.
// Non-empty means the versions file does not pin something a block uses.
func Unpinned(content string) []string {
	var missing []string
	repo := ""
	for _, line := range strings.Split(content, "\n") {
		if m := repoLineRE.FindStringSubmatch(line); m != nil {
			repo = m[2]
		}
		if !strings.Contains(line, Pin) {
			continue
		}
		name := unpinnedName(line)
		if revLineRE.MatchString(line) && repo != "" {
			name = repo
		}
		if !slices.Contains(missing, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

// unpinnedName is what a line's placeholder stands in for, read from the line.
func unpinnedName(line string) string {
	trimmed := strings.TrimSpace(line)
	for _, suffix := range []string{"@" + Pin, `="` + Pin + `"`} {
		if before, _, found := strings.Cut(trimmed, suffix); found {
			before = strings.TrimPrefix(before, "- ")
			before = strings.TrimPrefix(before, "uses: ")
			return strings.Trim(strings.TrimSpace(before), `"`)
		}
	}
	return trimmed
}

// UnpinnedList writes names one to a line, indented beneath the sentence that
// precedes it, so a refusal stays readable however many pins it names.
func UnpinnedList(names []string) string {
	return "\n  " + strings.Join(names, "\n  ")
}

var (
	uvxCommandRE = regexp.MustCompile(`\b(?:uvx|uv\s+tool\s+run)\s+(.*)$`)
	uvRunRE      = regexp.MustCompile(`\buv\s+run\s+(.*)$`)
	// What ends one shell command and starts the next on the same line.
	commandBreakRE = regexp.MustCompile(`&&|[;|]`)
	// A package at one release or commit, or one read from a variable.
	releasedRE = regexp.MustCompile(`(?:==|@)(?:v?\d|[0-9a-f]{40}\b|[${])`)
	// A path, or a whole spec held in a variable. uv fetches neither by name.
	localSpecRE = regexp.MustCompile(`^[./~$]`)
	// The flags of uv that take a separate value, so the value is not read as the
	// tool. An unlisted one refuses the file, and names the value.
	uvValueFlags = []string{
		"--python", "-p", "--exclude-newer", "--from", "--with", "-w", "--with-requirements", "--with-editable",
		"--index", "--default-index", "--index-url", "-i", "--extra-index-url", "--constraints", "-c", "--overrides",
		"--group", "--extra", "--package", "--project", "--directory", "--env-file", "--cache-dir", "--resolution",
	}
)

// FreshResolves names each Python tool or package that content fetches by name
// at no release: `uvx <tool>`, `uvx --from <package>`, or a `--with <package>`
// on uvx or `uv run`. Each run of one takes whatever is newest on that day.
// Comments are skipped, and a command continued by a backslash is read whole.
func FreshResolves(content string) []string {
	var fresh []string
	command := ""
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if continued, more := strings.CutSuffix(line, "\\"); more {
			command += continued + " "
			continue
		}
		for _, part := range commandBreakRE.Split(command+line, -1) {
			if m := uvxCommandRE.FindStringSubmatch(part); m != nil {
				tool, packages := uvArguments(m[1])
				if tool != "" && !slices.ContainsFunc(packages, func(p string) bool { return strings.HasPrefix(p, "--from ") }) {
					packages = append(packages, "uvx "+tool)
				}
				fresh = append(fresh, unreleased(packages)...)
			} else if m := uvRunRE.FindStringSubmatch(part); m != nil {
				_, packages := uvArguments(m[1])
				fresh = append(fresh, unreleased(packages)...)
			}
		}
		command = ""
	}
	return fresh
}

// uvArguments reads uv's own arguments, which end at the first word that is
// neither a flag nor a flag's value. It returns that word, and each package a
// `--from` or `--with` names, written `<flag> <package>`.
func uvArguments(arguments string) (command string, packages []string) {
	words := strings.Fields(arguments)
	for i := 0; i < len(words); i++ {
		word := strings.Trim(words[i], `"'`)
		if !strings.HasPrefix(word, "-") {
			return word, packages
		}
		flag, value, joined := strings.Cut(word, "=")
		if !joined && slices.Contains(uvValueFlags, flag) && i+1 < len(words) {
			i++
			value = strings.Trim(words[i], `"'`)
		}
		switch flag {
		case "--from", "--with", "-w":
			packages = append(packages, flag+" "+value)
		}
	}
	return "", packages
}

func unreleased(packages []string) []string {
	return slices.DeleteFunc(packages, func(named string) bool {
		_, spec, _ := strings.Cut(named, " ")
		return releasedRE.MatchString(spec) || localSpecRE.MatchString(spec)
	})
}

// HookFor returns the declared pin for a repo URL, and whether it is managed.
func (t *Toolchain) HookFor(repo string) (Hook, bool) {
	for _, hook := range t.Hooks {
		if hook.Repo == repo {
			return hook, true
		}
	}
	return Hook{}, false
}

// RevFor returns the pinned tag for a repo URL, and whether it is managed.
func (t *Toolchain) RevFor(repo string) (string, bool) {
	hook, managed := t.HookFor(repo)
	return hook.Rev, managed
}

// ApplyRevs rewrites each `rev:` line in a block to the manifest's pin for the
// repo it belongs to: `<sha>  # frozen: <tag>` where a commit is declared, and
// the tag otherwise. The pin replaces any comment on the line. A repo the manifest
// does not manage is left alone, so a block's Pin survives for Unpinned to
// report.
func (t *Toolchain) ApplyRevs(content string) string {
	lines := strings.Split(content, "\n")
	currentRepo := ""

	for i, line := range lines {
		if m := repoLineRE.FindStringSubmatch(line); m != nil {
			currentRepo = m[2]
			continue
		}
		m := revLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if hook, managed := t.HookFor(currentRepo); managed {
			lines[i] = m[1] + hook.configRev()
		}
	}
	return strings.Join(lines, "\n")
}

// ActionFor returns the declared pin for an action, and whether it is managed.
func (t *Toolchain) ActionFor(uses string) (Action, bool) {
	for _, action := range t.Actions {
		if action.Uses == uses {
			return action, true
		}
	}
	return Action{}, false
}

// ApplyActionVersions rewrites each `uses: owner/action@ref` to the manifest's
// pin. An action declared with a commit takes `@<sha> # <version>`, replacing
// whatever ref and release comment the line held, so an older commit moves. One
// declared by tag takes the tag, except on a line already pinned to a commit,
// because a tag there would loosen the pin. A local workflow reference
// (`uses: ./...`) and any action the manifest does not pin are left alone.
func (t *Toolchain) ApplyActionVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := usesLineRE.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		action, managed := t.ActionFor(m[2])
		switch {
		case !managed:
		case action.Sha != "":
			note := strings.TrimRight(m[3], " \t")
			if release := releaseCommentRE.FindStringSubmatch(note); release != nil {
				note = ""
				if release[1] != "" {
					note = " " + release[1]
				}
			}
			lines[i] = m[1] + m[2] + "@" + action.Sha + " # " + action.Version + note
		case !commitRefRE.MatchString(line):
			lines[i] = m[1] + m[2] + "@" + action.Version + m[3]
		}
	}
	return strings.Join(lines, "\n")
}

// ToolVersion returns the pinned version for a Go module, and whether it is managed.
func (t *Toolchain) ToolVersion(module string) (string, bool) {
	for _, tool := range t.Tools {
		if tool.Module == module {
			return tool.Version, true
		}
	}
	return "", false
}

// ApplyToolVersions rewrites each `go install <module>@<ref>` to the manifest's
// pinned version. A module the manifest does not pin is left alone.
func (t *Toolchain) ApplyToolVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := goInstallRE.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		if version, managed := t.ToolVersion(m[2]); managed {
			lines[i] = m[1] + m[2] + "@" + version + m[3]
		}
	}
	return strings.Join(lines, "\n")
}

// RuntimeVersion returns the pinned version for a runtime, and whether it is managed.
func (t *Toolchain) RuntimeVersion(name string) (string, bool) {
	for _, runtime := range t.Runtimes {
		if runtime.Name == name {
			return runtime.Version, true
		}
	}
	return "", false
}

// ApplyDependencyVersions rewrites each `- <module>@<ref>` list item to the
// tools pin for that module, which is how a `language: golang` hook installs
// the release CI does. A quoted `- "<package>@<ref>"` takes the release the
// package's hook repo pins. A module or package the manifest does not pin is
// left alone.
func (t *Toolchain) ApplyDependencyVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		if m := packageLineRE.FindStringSubmatch(line); m != nil {
			if version, derived := t.HookPinnedVersion(m[2]); derived {
				lines[i] = m[1] + `"` + m[2] + "@" + version + `"`
			}
			continue
		}
		m := dependencyLineRE.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		if version, managed := t.ToolVersion(m[2]); managed {
			lines[i] = m[1] + m[2] + "@" + version
		}
	}
	return strings.Join(lines, "\n")
}

// ApplyPreCommitPins runs every substitution a pre-commit config takes: hook
// revs, the modules a local Go hook installs, the schema catalogs it reads,
// and the binary releases a system hook checks for.
func (t *Toolchain) ApplyPreCommitPins(content string) string {
	return t.ApplyBinaryVersions(t.ApplySchemaPins(t.ApplyDependencyVersions(t.ApplyRevs(content))))
}

// ApplySchemaPins rewrites `<name>_version="X"` and `<name>_commit="X"` shell
// assignments to what the manifest pins for that schema catalog. A name the
// manifest does not pin as a schema is left alone.
func (t *Toolchain) ApplySchemaPins(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := binaryLineRE.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		if value, managed := t.schemaField(m[2], m[3]); managed {
			lines[i] = fmt.Sprintf("%s%s_%s=%q", m[1], m[2], m[3], value)
		}
	}
	return strings.Join(lines, "\n")
}

// schemaField is a schema catalog's version or commit, and whether the manifest
// pins it. A catalog holding no per-release sets declares no version, so a line
// asking for one keeps its placeholder and Unpinned refuses the file.
func (t *Toolchain) schemaField(name, field string) (string, bool) {
	for _, schema := range t.Schemas {
		if schema.Name != name {
			continue
		}
		switch field {
		case "version":
			return schema.Version, schema.Version != ""
		case "commit":
			return schema.Commit, true
		}
	}
	return "", false
}

// ApplyRuntimeVersions rewrites `<name>-version: X` inputs to the manifest's
// pinned version. `<name>-version-file:` does not match — that points at a file
// in the repo, which is the repo's business, not the manifest's.
func (t *Toolchain) ApplyRuntimeVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := runtimeLineRE.FindStringSubmatch(line)
		if len(m) < 3 {
			continue
		}
		if version, managed := t.RuntimeVersion(m[2]); managed {
			lines[i] = fmt.Sprintf("%s%s-version: %q", m[1], m[2], version)
		}
	}
	return strings.Join(lines, "\n")
}

// ApplyUvxVersions rewrites `uvx <tool>@<version>` to the release that tool's
// pre-commit hook pins. A tool with no hook in hookPinnedTools is left alone.
//
// CI runs these through uvx rather than `uv run` because `uv run ruff` resolves
// ruff from the repo's own dependencies, and a repo that treats ruff as a fleet
// tool rather than a project dependency does not declare it — CI then failed to
// spawn the binary instead of linting.
func (t *Toolchain) ApplyUvxVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := uvxLineRE.FindStringSubmatch(line)
		if len(m) < 5 {
			continue
		}
		if version, derived := t.HookPinnedVersion(m[2]); derived {
			lines[i] = m[1] + m[2] + "@" + version + m[4]
		}
	}
	return strings.Join(lines, "\n")
}

// ApplyPythonToolPins rewrites the date and the version of each
// `uvx --exclude-newer <date> <tool>@<version>` to the tool's declared pin. A
// tool the manifest does not pin is left alone.
func (t *Toolchain) ApplyPythonToolPins(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		m := uvxDatedRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, tool := range t.PythonTools {
			if tool.Name == m[4] {
				lines[i] = m[1] + tool.ExcludeNewer + m[3] + tool.Name + "@" + tool.Version + m[6]
			}
		}
	}
	return strings.Join(lines, "\n")
}

// ApplyActionReleaseInputs sets the input naming the tool's release on each
// step whose action downloads that tool, to the release the tool's binary
// resolves as. Only an input inside that step's `with:` is read, so another
// action's input of the same name is left alone. A step without the input
// gains it, because left out the action installs whatever release is newest.
func (t *Toolchain) ApplyActionReleaseInputs(content string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		if !stepStartRE.MatchString(lines[i]) {
			out = append(out, lines[i])
			i++
			continue
		}
		end := stepEnd(lines, i)
		out = append(out, t.pinStepRelease(lines[i:end])...)
		i = end
	}
	return strings.Join(out, "\n")
}

// pinStepRelease returns one step's lines with its downloading action's release
// input set, or the lines unchanged where the step uses no such action.
func (t *Toolchain) pinStepRelease(step []string) []string {
	keyColumn := itemKeyColumn(step[0])
	usesAt, withAt := -1, -1
	for i, line := range step {
		key := strings.TrimLeft(line, " ")
		if i == 0 {
			key = strings.TrimLeft(strings.TrimPrefix(key, "-"), " ")
		} else if leadingSpaces(line) != keyColumn {
			continue
		}
		switch {
		case strings.HasPrefix(key, "uses:"):
			usesAt = i
		case strings.HasPrefix(key, "with:"):
			withAt = i
		}
	}
	if usesAt < 0 {
		return step
	}
	m := usesLineRE.FindStringSubmatch(step[usesAt])
	if m == nil {
		return step
	}
	release := downloadingActions[m[2]]
	version, managed := t.BinaryVersion(release.binary)
	if release.input == "" || !managed {
		return step
	}
	input := fmt.Sprintf("%s: %q", release.input, version)

	if withAt < 0 {
		pad := strings.Repeat(" ", keyColumn)
		return slices.Concat(step[:usesAt+1], []string{pad + "with:", pad + "  " + input}, step[usesAt+1:])
	}
	// A flow mapping such as `with: {enable-cache: true}` is left to its author,
	// since a second `with:` key would make the step invalid.
	if !withLineRE.MatchString(step[withAt]) {
		return step
	}
	childIndent := -1
	for j := withAt + 1; j < len(step); j++ {
		line := step[j]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if leadingSpaces(line) <= keyColumn {
			break
		}
		if childIndent < 0 {
			childIndent = leadingSpaces(line)
		}
		in := inputLineRE.FindStringSubmatch(line)
		if len(in) < 4 || len(in[1]) != childIndent || in[2] != release.input {
			continue
		}
		// An expression is its author's choice of where the release comes from,
		// such as a version read from a Dockerfile, so it stays as written.
		if strings.HasPrefix(in[3], "${{") {
			return step
		}
		// A value already naming the release stays as written, quoted or not.
		if strings.Trim(in[3], `"'`) != version {
			step = slices.Clone(step)
			step[j] = strings.Repeat(" ", childIndent) + input
		}
		return step
	}
	if childIndent < 0 {
		childIndent = keyColumn + 2
	}
	return slices.Concat(step[:withAt+1], []string{strings.Repeat(" ", childIndent) + input}, step[withAt+1:])
}

// stepEnd is the index of the first line after the list item starting at
// start: the next non-blank line indented less than the item's keys.
func stepEnd(lines []string, start int) int {
	keyColumn := itemKeyColumn(lines[start])
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" && leadingSpaces(lines[i]) < keyColumn {
			return i
		}
	}
	return len(lines)
}

// itemKeyColumn is the column a list item's keys start at: the first
// character after its dash and the spaces following it.
func itemKeyColumn(line string) int {
	afterDash := strings.Index(line, "-") + 1
	return afterDash + leadingSpaces(line[afterDash:])
}

func leadingSpaces(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

// ApplyWorkflowPins rewrites the pins a workflow forge did not write shares
// with the one it did: actions and the release each downloads, `go install`
// tools, uvx tools, binaries and the hosted runner image. A runtime version is
// left alone, because a hand-written matrix may test several on purpose.
func (t *Toolchain) ApplyWorkflowPins(content string) string {
	return t.ApplyRunnerLabels(t.ApplyPythonToolPins(t.ApplyUvxVersions(t.ApplyBinaryVersions(t.ApplyToolVersions(t.ApplyActionReleaseInputs(t.ApplyActionVersions(content)))))))
}

var (
	// pinnedImageRE is a label naming one Ubuntu image release.
	pinnedImageRE = regexp.MustCompile(`^ubuntu-[0-9]{2}\.[0-9]{2}$`)
	// pinnedXcodeImageRE is a label naming the macOS image of one Xcode major.
	pinnedXcodeImageRE = regexp.MustCompile(`^xcode-[0-9]+$`)
	// labelTokenRE is a maximal run of the characters a runner label is made
	// of, so `ubuntu-24.04-arm` and `my-ubuntu-latest` arrive whole and are
	// never mistaken for the label inside them.
	labelTokenRE = regexp.MustCompile(`[A-Za-z0-9._-]+`)
	// listItemRE is a YAML block-list item, capturing its indent.
	listItemRE = regexp.MustCompile(`^( *)-(\s|$)`)
)

// runnerFamily is one kind of hosted label a workflow may name, and the pin
// each label of that kind takes.
type runnerFamily struct {
	matches func(token string) bool
	pin     string
}

// runnerFamilies are the hosted labels ApplyRunnerLabels rewrites: every
// general-purpose Ubuntu label, `ubuntu-latest` or a release such as
// `ubuntu-24.04`, to the hosted image, and every Xcode image such as
// `xcode-26` to the macOS image.
func (t *Toolchain) runnerFamilies() []runnerFamily {
	return []runnerFamily{
		{matches: func(token string) bool { return token == "ubuntu-latest" || pinnedImageRE.MatchString(token) }, pin: t.HostedRunner},
		{matches: pinnedXcodeImageRE.MatchString, pin: t.MacOSRunner},
	}
}

// ApplyRunnerLabels rewrites each label of a runnerFamilies family in a
// workflow to that family's pin, where the declaration pins one. That covers
// runs-on values and OS matrices alike.
//
// Left alone: a variant such as `ubuntu-24.04-arm`, which names a different
// machine; a `macos-` label, which names macOS rather than an Xcode; a label
// right after `:` or `/`, which is an image tag such as `base:ubuntu-22.04`;
// a comment line, which is prose about a runner; and a list naming two
// distinct labels of one family, which tests several releases on purpose and
// would collapse into one release named twice.
func (t *Toolchain) ApplyRunnerLabels(content string) string {
	for _, family := range t.runnerFamilies() {
		if family.pin == "" {
			continue
		}
		lines := strings.Split(content, "\n")
		held := multiReleaseLists(lines, family.matches)
		for i, line := range lines {
			if held[i] {
				continue
			}
			spans := runnerLabelSpans(line, family.matches)
			for j := len(spans) - 1; j >= 0; j-- {
				line = line[:spans[j][0]] + family.pin + line[spans[j][1]:]
			}
			lines[i] = line
		}
		content = strings.Join(lines, "\n")
	}
	return content
}

// runnerLabelSpans is where each label matches holds for sits in one line, and
// none on a comment line.
func runnerLabelSpans(line string, matches func(token string) bool) [][]int {
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return nil
	}
	var spans [][]int
	for _, loc := range labelTokenRE.FindAllStringIndex(line, -1) {
		if loc[0] > 0 && (line[loc[0]-1] == ':' || line[loc[0]-1] == '/') {
			continue
		}
		if matches(line[loc[0]:loc[1]]) {
			spans = append(spans, loc)
		}
	}
	return spans
}

// listItemIndent is the indent of a YAML block-list item, and whether the line
// is one.
func listItemIndent(line string) (int, bool) {
	match := listItemRE.FindStringSubmatch(line)
	if len(match) < 2 {
		return 0, false
	}
	return len(match[1]), true
}

// multiReleaseLists marks every line of a flow list or block list that names
// two or more distinct labels that matches holds for. A block list runs from
// an item to the last line indented under it or beside it at the same indent.
func multiReleaseLists(lines []string, matches func(token string) bool) map[int]bool {
	held := map[int]bool{}
	labelsIn := func(from, to int) map[string]bool {
		labels := map[string]bool{}
		for _, line := range lines[from:to] {
			for _, span := range runnerLabelSpans(line, matches) {
				labels[line[span[0]:span[1]]] = true
			}
		}
		return labels
	}
	for i := range lines {
		if len(labelsIn(i, i+1)) > 1 {
			held[i] = true
		}
	}
	for i := 0; i < len(lines); {
		indent, isItem := listItemIndent(lines[i])
		if !isItem {
			i++
			continue
		}
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" {
			nextIndent, nextIsItem := listItemIndent(lines[end])
			deeper := len(lines[end])-len(strings.TrimLeft(lines[end], " ")) > indent
			if !deeper && (!nextIsItem || nextIndent != indent) {
				break
			}
			end++
		}
		if len(labelsIn(i, end)) > 1 {
			for j := i; j < end; j++ {
				held[j] = true
			}
		}
		i = end
	}
	return held
}

// ApplyUvxPython rewrites the interpreter `uvx --python <version>` asks for to
// the python floor. A floor the manifest does not declare leaves the line
// alone, so a block's Pin survives for Unpinned to report.
func (t *Toolchain) ApplyUvxPython(content string) string {
	version, managed := t.RuntimeVersion("python")
	if !managed {
		return content
	}
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if m := uvxPythonRE.FindStringSubmatch(line); m != nil {
			lines[i] = m[1] + version + m[3]
		}
	}
	return strings.Join(lines, "\n")
}

// ApplyAll runs every substitution a generated file may need.
func (t *Toolchain) ApplyAll(content string) string {
	return t.ApplyUvxPython(t.ApplyPythonToolPins(t.ApplyUvxVersions(t.ApplyBinaryVersions(t.ApplyRuntimeVersions(t.ApplyToolVersions(t.ApplyActionReleaseInputs(t.ApplyActionVersions(t.ApplyPreCommitPins(content)))))))))
}

// HookPinnedVersion is the upstream release a tool's hook rev wraps, and whether
// the tool's version comes from a hook at all.
func (t *Toolchain) HookPinnedVersion(tool string) (string, bool) {
	repo, derived := hookPinnedTools[tool]
	if !derived {
		return "", false
	}
	rev, managed := t.RevFor(repo)
	if !managed {
		return "", false
	}
	return strings.TrimPrefix(rev, "v"), true
}

// BinaryVersion returns the pinned version for a released binary, and whether
// it is managed. A tool with a hook takes the release that hook pins.
func (t *Toolchain) BinaryVersion(name string) (string, bool) {
	if version, derived := t.HookPinnedVersion(name); derived {
		return version, true
	}
	for _, binary := range t.Binaries {
		if binary.Name == name {
			return binary.Version, true
		}
	}
	return "", false
}

// binaryIntegrity returns the sha256, arm64 sha256 or commit the manifest pins
// for a released binary. An entry that leaves the field empty does not manage
// it, so a block line asking for it keeps its placeholder and Unpinned refuses
// the file.
func (t *Toolchain) binaryIntegrity(name, field string) (string, bool) {
	for _, binary := range t.Binaries {
		if binary.Name != name {
			continue
		}
		value := binary.Sha256
		switch field {
		case "sha256_arm64":
			value = binary.Sha256Arm64
		case "commit":
			value = binary.Commit
		}
		return value, value != ""
	}
	return "", false
}

// ApplyBinaryVersions rewrites `<name>_version="X"`, `<name>_sha256="X"`,
// `<name>_sha256_arm64="X"` and `<name>_commit="X"` shell assignments in a
// block to what the manifest pins.
// An unmanaged name is left alone, so a block can still use the same shape for
// a version the manifest does not own.
func (t *Toolchain) ApplyBinaryVersions(content string) string {
	lines := strings.Split(content, "\n")

	for i, line := range lines {
		m := binaryLineRE.FindStringSubmatch(line)
		if len(m) < 4 {
			continue
		}
		value, managed := t.BinaryVersion(m[2])
		if m[3] != "version" {
			value, managed = t.binaryIntegrity(m[2], m[3])
		}
		if managed {
			lines[i] = fmt.Sprintf("%s%s_%s=%q", m[1], m[2], m[3], value)
		}
	}
	return strings.Join(lines, "\n")
}

// sortRuntimes keeps the derived list stable, so two reads of one declaration
// generate identical configs.
func sortRuntimes(runtimes []Runtime) {
	sort.Slice(runtimes, func(i, j int) bool { return runtimes[i].Name < runtimes[j].Name })
}
