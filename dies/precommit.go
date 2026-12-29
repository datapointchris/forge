package dies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// PreCommit generates .pre-commit-config.yaml and deploys the tool configs the
// generated hooks read.
//
// Which blocks apply, and where each one runs, come from the repo's declared
// components — the same source CI reads, never a filesystem probe. A probe
// such as `-f frontend/package.json` misses a frontend in web/ or client/, and
// cannot say which directory a stack lives in.
//
// It does not merge pyproject.toml. That is the `pyproject` die, kept separate
// because coupling a cheap settings change to a whole toolchain rollout is what
// stops the cheap change being made.
//
// The generated config sets default_stages, so a repo missing it is drift
// against the generated text rather than a finding of its own.
type PreCommit struct{}

func (PreCommit) Name() string { return "precommit" }

func (PreCommit) Description() string {
	return "Generate .pre-commit-config.yaml from the standard blocks for the declared components, deploy the tool configs its hooks read and the scripts they run, and — where the registry declares the repo — install the git hooks for every stage it uses."
}

func (PreCommit) Tags() []string {
	return []string{"pre-commit", "standardization", "golden-path"}
}

type preCommitState struct {
	basis        maintenance
	config       generatedFile
	configs      []generatedFile
	missingHooks []string
	blockers     []reconcile.Change
}

func (s preCommitState) Summary() string {
	if !s.basis.applicable() {
		// The only blockers reachable here are the stranded tool configs, and
		// the plain reason contradicts them: it says forge wrote nothing to
		// maintain while three files it deploys are sitting there.
		// Named with the verb that shows them, not with their paths. This row
		// renders under plan, which keeps Automatic repairs and so has nothing
		// to offer here — stating the fault without the way onward leaves a
		// converged row that reads as broken.
		if len(s.blockers) > 0 {
			return fmt.Sprintf("declares no toolchain, and %s forge deploys sit here with no stamped %s beside them; `check` names them",
				reconcile.Plural(len(s.blockers), "file", "files"), precommit.ConfigPath)
		}
		return s.basis.reason()
	}
	return fmt.Sprintf("pre-commit current (%s deployed)", reconcile.Plural(len(s.configs)+1, "file", "files"))
}

// maintenance is why this die has something to say about a repo, or why it has
// nothing.
//
// One value rather than a run of bools. The answer it replaced returned two
// adjacent bools distinguished only by position, so transposing them at a
// return statement compiled clean and passed go vet.
type maintenance int

const (
	// unmaintained: the registry declares nothing and forge has left no config
	// here to keep right.
	unmaintained maintenance = iota

	// unstamped: a .pre-commit-config.yaml is here without forge's stamp, so
	// forge did not write it and will not take it.
	unstamped

	// byDeclaration: the registry declares the repo's components. The answer
	// for a repo somebody works in.
	byDeclaration

	// byStamp: forge wrote the config and stamped it, and the registry has gone
	// quiet about the repo. Forge wrote the file, so forge owns keeping it
	// right, and a registry silent about which stacks are there has not
	// unwritten it.
	byStamp
)

func (m maintenance) applicable() bool { return m == byDeclaration || m == byStamp }

// reason is what the row says when this die has nothing to do.
//
// Two states, not one. Declaring the repo in the first deploys the standard
// files; declaring it in the second deploys nothing and surfaces the unmarked
// hooks instead, so one sentence covering both sends half the readers at the
// wrong remedy.
func (m maintenance) reason() string {
	switch m {
	case unmaintained:
		return "declares no toolchain, and forge has written nothing here to maintain"
	case unstamped:
		return "declares no toolchain, and the " + precommit.ConfigPath + " here carries no " +
			stampMark + " stamp, so forge did not write it"
	case byDeclaration, byStamp:
	}
	return ""
}

// maintained decides whether this die has anything to say about a repo, and
// what it should generate if so.
//
// Asking the declaration alone would strand every repo forge has written to but
// does not track, holding whatever it last generated, with every verb reporting
// converged because nothing looked.
//
// An undeclared repo is generated as if it declared no components. That is not
// the same as "the generic blocks only": Generate adds the commit-message blocks
// whenever the target is a git repo, whatever components it declares. A stack the registry
// stopped naming is not guessed at from what happens to be on disk.
//
// First deployment is untouched. Without a stamp there is no file, so a repo
// forge has never written to stays untouched however it is reached — which is
// what keeps the reasoning in runner.ActiveRepos intact.
//
// byStamp is what the caller narrows on. A stamp says forge wrote these files;
// it says nothing about hooks forge never installed, and installing them would
// put a commit gate on a repo nobody works in and build every hook environment
// the config forge last wrote there names.
func maintained(declared *config.Toolchain, existing string) (*config.Toolchain, maintenance) {
	if declared != nil {
		return declared, byDeclaration
	}
	if existing == "" {
		return nil, unmaintained
	}
	if !strings.HasPrefix(existing, toolchain.StampPrefix) {
		return nil, unstamped
	}
	return &config.Toolchain{}, byStamp
}

// strandedToolConfigs reports the generic tool configs left behind when the one
// file carrying forge's stamp is gone.
//
// The stamp authorizing maintenance of four files lives in only one of them.
// Delete .pre-commit-config.yaml and the other three return to exactly what
// this die exists to end: forge wrote them, no verb can reach them, and every
// one reports converged because nothing looked.
//
// All three present or nothing, which is what makes this affordable with no
// stamp to read. Forge deploys the three together, so a repo holding the whole
// set is one forge wrote to, while a repo keeping its own .editorconfig alone
// is not. That evidence is weaker than a stamp and is allowed to be, because
// what it authorizes is a report — the finding is ByHand, so apply cannot reach
// it and nothing here is written, overwritten or removed.
func strandedToolConfigs(root string, basis maintenance) []reconcile.Change {
	// Only where no config is present at all. An unstamped one means the repo
	// has a pre-commit setup of its own, and these files are plausibly part of
	// it rather than forge's leftovers.
	if basis != unmaintained {
		return nil
	}

	// Any spelling counts, not just the one forge writes now. Almost every repo
	// in the portfolio still holds a superseded spelling, and looking only for
	// the current one would take this finding silent across all of them.
	var generic []string
	for _, tool := range precommit.ToolConfigs {
		if tool.Category != "" {
			continue
		}
		found := ""
		for _, rel := range append([]string{tool.Rel}, tool.Supersedes...) {
			if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
				found = rel
				break
			}
		}
		if found == "" {
			return nil
		}
		generic = append(generic, found)
	}

	var changes []reconcile.Change
	for _, rel := range generic {
		changes = append(changes, blocker(rel, fmt.Sprintf(
			"%s is a forge tool config with no %s beside it to carry the %s stamp; "+
				"expected the repo's toolchain declared in the registry, or %s removed",
			rel, precommit.ConfigPath, stampMark, rel)))
	}
	return changes
}

// unattributable reports whether a file at a managed path can be shown to be
// neither forge's nor safe to replace.
//
// A marker settles it outright. Without one there is still something forge can
// prove: a file whose settings match the template it is about to write is
// forge's own output from before these files were marked, so writing the marker
// in is forge adopting what it already put there rather than taking someone's.
// Every managed file in the portfolio predates the marker, and without that
// second test the first run would report all of them and maintain none.
//
// Settings, not bytes. These templates carry long explanatory comments and those
// get rewritten on their own — the reason 30 .editorconfig files in the
// portfolio differ from the current template is one rewritten comment paragraph,
// with every key identical. A person adjusting a config changes a setting, so
// comparing the settings is what separates the two cases. Every one of these
// formats comments with # or //, which is the same property that lets them
// carry the marker at all.
//
// Anything else is a file forge cannot account for. It is reported, and the
// finding carries the two ways out.
func unattributable(root, rel, want string) bool {
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		// Absent, so there is nothing to attribute and nothing to lose.
		return false
	}
	if !handWritten(root, rel) {
		return false
	}
	return settings(string(data)) != settings(want)
}

// settings is a config body with its comments and blank lines dropped, so two
// bodies compare on what they configure rather than on what they explain.
func settings(body string) string {
	var kept []string
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "\n")
}

// supersededSpelling decides what to do about a config still on disk under the
// spelling this one replaces.
//
// Removable when its content means the same as what forge is writing at the new
// path. That is a weaker claim than "forge wrote this file", and it is the only
// one a removal needs: the same content lands at the new path in the same run,
// so removing the old one loses nothing. No marker can be asked for here, since
// the whole reason for the new spelling is that the old format cannot carry one.
//
// Where the content differs it is reported and left alone. Both tools prefer the
// superseded spelling, so a repo keeping one is running that config rather than
// forge's, and only a person can say which was meant.
func supersededSpelling(root, spelling, rel, want string) (generatedFile, *reconcile.Change) {
	data, err := os.ReadFile(filepath.Join(root, spelling))
	if err != nil {
		return generatedFile{}, nil
	}

	// Parsed and differing are separate answers. A .markdownlint.jsonc carries
	// // comments by definition and the YAML parser rejects them, so folding
	// the parse error into the mismatch would report a difference nothing
	// measured. Both refuse the removal, which is the safe direction, and only
	// one of them is a claim about the content.
	same, err := sameConfig(data, []byte(want))
	if err != nil {
		finding := blockerWithFix(spelling,
			fmt.Sprintf("%s overrides %s and could not be parsed; expected only %s", spelling, rel, rel),
			fmt.Sprintf("merge %s into %s by hand, then delete %s", spelling, rel, spelling))
		return generatedFile{}, &finding
	}
	if !same {
		finding := blockerWithFix(spelling,
			fmt.Sprintf("%s overrides %s and differs from it; expected only %s", spelling, rel, rel),
			fmt.Sprintf("merge %s into %s by hand, then delete %s", spelling, rel, spelling))
		return generatedFile{}, &finding
	}
	// want is empty, which is what makes this a retraction rather than a write.
	return generatedFile{rel: spelling, have: string(data), exists: true, supersededBy: rel}, nil
}

// replacementInPlace reports whether the config that supersedes this spelling is
// on disk and carries what forge writes there.
//
// The removal's whole justification is that the same content lands at the new
// path in the same run. reconcile.Apply continues past a failed change, so
// without this a write that failed followed by a removal that succeeded leaves
// the repo with no config for that tool at all — and the next check reports it
// converged, because the superseded file is gone and the new one is pending.
//
// Read from disk here rather than trusted from the plan, for the same reason
// every other Perform precondition is: the plan was printed before apply ran.
func replacementInPlace(root string, state preCommitState, spelling string) bool {
	for _, tool := range precommit.ToolConfigs {
		if !slices.Contains(tool.Supersedes, spelling) {
			continue
		}
		for _, file := range state.configs {
			if file.rel == tool.Rel {
				return readGenerated(root, tool.Rel, file.want).matches()
			}
		}
	}
	return false
}

// sameConfig reports whether two config bodies carry the same data.
//
// yaml.v3 reads both spellings, JSON being a subset of YAML, so the comparison
// needs one parser rather than one per format.
func sameConfig(a, b []byte) (bool, error) {
	var left, right any
	if err := yaml.Unmarshal(a, &left); err != nil {
		return false, err
	}
	if err := yaml.Unmarshal(b, &right); err != nil {
		return false, err
	}
	return reflect.DeepEqual(left, right), nil
}

// owedPreCommit is the config the precommit die would write to a repo, with
// what it read to decide.
type owedPreCommit struct {
	blocksFS       fs.FS
	existing       string
	declared       *config.Toolchain
	basis          maintenance
	customSections map[string]string
	observed       precommit.Observed
	// unreadable is why the existing config does not parse. The keys it holds
	// outside forge's own then cannot be carried, so nothing is written over it.
	unreadable error
	// wanted is "" where the basis is not applicable.
	wanted string
}

func preCommitOwed(ctx context.Context, t reconcile.Target) (owedPreCommit, error) {
	blocksFS, err := fs.Sub(t.Assets.PreCommit, "blocks")
	if err != nil {
		return owedPreCommit{}, err
	}
	owed := owedPreCommit{blocksFS: blocksFS}
	if data, err := os.ReadFile(filepath.Join(t.Repo.Path, precommit.ConfigPath)); err == nil {
		owed.existing = string(data)
	}

	owed.declared, owed.basis = maintained(t.Repo.Toolchain, owed.existing)
	if !owed.basis.applicable() {
		return owed, nil
	}

	owed.customSections = precommit.ExtractCustomSections(owed.existing)
	scripts, err := shebangScripts(ctx, t)
	if err != nil {
		return owedPreCommit{}, fmt.Errorf("listing the tracked files for the script hooks: %w", err)
	}
	repoKeys, err := precommit.RepoTopLevelKeys(owed.existing)
	owed.unreadable = err
	owed.observed = precommit.Observed{
		Versioning:        precommit.Versioning(t.Versioned()),
		Scripts:           scripts,
		GoSemanticRelease: ci.InvokesGoSemanticRelease(t.Repo.Path),
		RepoTopLevelKeys:  repoKeys,
	}
	owed.wanted, err = precommit.Generate(blocksFS, t.Assets.Manifest, owed.declared, owed.customSections, owed.observed)
	if err != nil {
		return owedPreCommit{}, err
	}
	return owed, nil
}

func (PreCommit) Observe(ctx context.Context, t reconcile.Target) (reconcile.Observation, error) {
	root := t.Repo.Path
	owed, err := preCommitOwed(ctx, t)
	if err != nil {
		return nil, err
	}
	declared, wanted := owed.declared, owed.wanted
	if !owed.basis.applicable() {
		return preCommitState{basis: owed.basis, blockers: strandedToolConfigs(root, owed.basis)}, nil
	}

	state := preCommitState{basis: owed.basis, config: readGenerated(root, precommit.ConfigPath, wanted)}
	if owed.unreadable != nil {
		state.blockers = append(state.blockers, blocker(precommit.ConfigPath,
			fmt.Sprintf("%s has YAML that does not parse (%v); expected a config pre-commit can read",
				precommit.ConfigPath, owed.unreadable)))
	}

	// Unmarked hooks abort a real sync rather than being destroyed. Surfacing
	// them is the whole point: the fix is adding markers, not letting the sync
	// take them.
	if owed.existing != "" {
		unknown, err := precommit.SafetyCheck(owed.existing, owed.blocksFS, declared, owed.customSections)
		if err != nil {
			return nil, err
		}
		if len(unknown) > 0 {
			state.blockers = append(state.blockers, blocker(precommit.ConfigPath,
				fmt.Sprintf("%s has %s outside any # > custom: section (%s); expected each inside a marked custom section",
					precommit.ConfigPath, reconcile.Plural(len(unknown), "unrecognized hook", "unrecognized hooks"), strings.Join(unknown, ", "))))
		}
	}

	// Its own item, so the config is still regenerated: that keeps the
	// override as it is, and only a person can say whether it should go.
	if len(owed.customSections) > 0 {
		standard, err := precommit.Generate(owed.blocksFS, t.Assets.Manifest, declared, nil, owed.observed)
		if err != nil {
			return nil, err
		}
		for _, id := range precommit.Shadowed(standard, owed.customSections) {
			state.blockers = append(state.blockers, blockerWithFix("custom hook "+id,
				fmt.Sprintf("custom hook %s replaces the standard hook %s; expected the standard one", id, id),
				fmt.Sprintf("remove %s from the custom section", id)))
		}
	}

	// Generate leaves the script block out of a repo declaring no Python, for
	// the reason precommit.PythonDeclared gives. The apps are still unread by
	// every Python hook, so that gap is named here rather than left silent. Its
	// own item, so the config still regenerates without the block.
	if scripts := owed.observed.Scripts; len(scripts) > 0 && !precommit.PythonDeclared(declared) {
		state.blockers = append(state.blockers, blocker(precommit.ScriptCategory+" block",
			fmt.Sprintf("%s run Python through uv (%s), and the registry declares no python component; "+
				"expected a python component in this repo's toolchain.components and a pyproject.toml with ruff and mypy in its dev group",
				reconcile.Plural(len(scripts), "app", "apps"), strings.Join(scripts, ", "))))
	}

	categories := precommit.DeclaredCategories(declared)
	for _, tool := range precommit.ToolConfigs {
		if tool.Category != "" && !slices.Contains(categories, tool.Category) {
			continue
		}
		content, err := fs.ReadFile(t.Assets.PreCommit, tool.Asset)
		if err != nil {
			return nil, fmt.Errorf("reading embedded %s: %w", tool.Asset, err)
		}
		want := string(content)
		if tool.Rel == ".shellcheckrc" {
			want += precommit.ShellcheckDisables(declared)
		}
		if tool.ToolchainOf != "" {
			if want, err = pinToolchain(want, t.Assets.Manifest, tool.ToolchainOf); err != nil {
				return nil, fmt.Errorf("%s: %w", tool.Rel, err)
			}
		}

		// A file at a managed path carrying none of forge's markers is a
		// person's, unless it is forge's own output from before these files
		// were marked. Reported rather than repaired, so check names it and
		// apply cannot reach it. Asked per file: one hand-written config is no
		// reason to stop deploying the others.
		if unattributable(root, tool.Rel, want) {
			state.blockers = append(state.blockers, blockerWithFix(tool.Rel,
				fmt.Sprintf("%s has no %s marker and differs from forge's template; expected the template", tool.Rel, markOf(want)),
				fmt.Sprintf("delete %s and run apply to take the template", tool.Rel)))
			continue
		}
		state.configs = append(state.configs, readGenerated(root, tool.Rel, want))

		for _, spelling := range tool.Supersedes {
			old, finding := supersededSpelling(root, spelling, tool.Rel, want)
			if finding != nil {
				state.blockers = append(state.blockers, *finding)
			}
			if old.managed() {
				state.configs = append(state.configs, old)
			}
		}
	}

	// A copy at the path without the marker is reported rather than replaced,
	// because forge cannot tell a local fix from a stale paste.
	for _, script := range precommit.HookScripts {
		if !slices.Contains(categories, script.Category) {
			continue
		}
		if handWritten(root, script.Rel) {
			state.blockers = append(state.blockers, blockerWithFix(script.Rel,
				fmt.Sprintf("%s has no %s line; expected the script forge writes", script.Rel, managedMark),
				fmt.Sprintf("delete %s, then run `forge repos apply precommit`", script.Rel)))
			continue
		}
		content, err := fs.ReadFile(t.Assets.PreCommit, script.Asset)
		if err != nil {
			return nil, fmt.Errorf("reading embedded %s: %w", script.Asset, err)
		}
		file := readGenerated(root, script.Rel, string(content))
		file.executable = true
		state.configs = append(state.configs, file)
	}

	// Measured whatever the basis is. A stamp does not authorize installing a
	// hook forge never installed, and it does not make an uninstalled stage
	// stop mattering either: the config names the stage, so the hooks it names
	// silently never run. Not measuring it let apply write that config and plan
	// then report converged over a config whose hooks do nothing.
	// Diff decides who may fix it; this decides whether anyone is told.
	state.missingHooks = uninstalledHooks(ctx, t, wanted)

	// A schema-valid config can still fail on the first commit, which is the
	// check `pre-commit validate-config` cannot make.
	for _, missing := range unresolvedNpmScripts(root, wanted) {
		state.blockers = append(state.blockers, blocker(precommit.ConfigPath, missing))
	}
	finding, err := validateConfig(ctx, wanted)
	switch {
	case err != nil:
		state.blockers = append(state.blockers, notValidated("generated config", err))
	case finding != "":
		state.blockers = append(state.blockers, blocker("generated config",
			"pre-commit validate-config rejects the config forge would write: "+finding))
	}

	return state, nil
}

// pinToolchain fills a template's toolchain.Pin with the toolchain release the
// declaration pins for language.
//
// A pin the declaration cannot fill refuses the repo, the answer Generate gives
// a block. The alternative ships a file naming a placeholder rustup cannot
// resolve, and every cargo call in that repo then fails.
func pinToolchain(template string, manifest *toolchain.Toolchain, language string) (string, error) {
	if lang, declared := manifest.LanguageFor(language); declared && lang.Toolchain != "" {
		template = strings.ReplaceAll(template, toolchain.Pin, lang.Toolchain)
	}
	if missing := toolchain.Unpinned(template); len(missing) > 0 {
		return "", fmt.Errorf("the versions file pins no %s toolchain (languages.%s.toolchain) for these:%s",
			language, language, toolchain.UnpinnedList(missing))
	}
	return template, nil
}

// manualStage is the one pre-commit stage git has no hook for. Its hooks run
// only when a person asks for them, so there is nothing to install.
const manualStage = "manual"

// installableStages is every stage the config names that a git hook runs, in a
// block or a custom section. Each has to be installed, or its hooks silently
// never run: a config declaring commit-msg without the git hook in place looks
// correct and does nothing.
//
// Read as YAML, because a custom section spells its list however its author did.
// A config that is not YAML names no stage here, and validateConfig reports it.
func installableStages(generated string) []string {
	var parsed struct {
		DefaultStages []string `yaml:"default_stages"`
		Repos         []struct {
			Hooks []struct {
				Stages []string `yaml:"stages"`
			} `yaml:"hooks"`
		} `yaml:"repos"`
	}
	if err := yaml.Unmarshal([]byte(generated), &parsed); err != nil {
		return nil
	}

	named := parsed.DefaultStages
	for _, repo := range parsed.Repos {
		for _, hook := range repo.Hooks {
			named = append(named, hook.Stages...)
		}
	}
	var stages []string
	for _, stage := range named {
		if stage != manualStage && !slices.Contains(stages, stage) {
			stages = append(stages, stage)
		}
	}
	return stages
}

// uninstalledHooks returns the stages the config uses whose git hook is absent.
func uninstalledHooks(ctx context.Context, t reconcile.Target, generated string) []string {
	if !t.Versioned() {
		return nil
	}

	dir := hooksDir(ctx, t)
	var missing []string
	for _, stage := range installableStages(generated) {
		data, err := os.ReadFile(filepath.Join(dir, stage))
		if err != nil || !strings.Contains(string(data), "pre-commit") {
			missing = append(missing, stage)
		}
	}
	return missing
}

// hooksDirKey is the memo key for where git runs a target's hooks from.
type hooksDirKey struct{}

// hooksDir is where git runs the target's hooks from. In a linked worktree .git
// is a file, and the hooks are the main checkout's, so .git/hooks names nothing
// there. Where git cannot answer, the path is .git/hooks.
//
// git's answer is kept on the target's memo, because every Perform observes the
// repo again and no die moves the directory. The files in it are read live. The
// fallback is not kept, so git is asked again next time.
func hooksDir(ctx context.Context, t reconcile.Target) string {
	if kept, ok := t.Memo.Load(hooksDirKey{}); ok {
		return kept.(string)
	}
	path, err := runIn(ctx, t.Repo.Path, "git", "rev-parse", "--git-path", "hooks")
	if err != nil || path == "" {
		return t.Path(".git", "hooks")
	}
	if !filepath.IsAbs(path) {
		path = t.Path(path)
	}
	t.Memo.Store(hooksDirKey{}, path)
	return path
}

// npmRunHook matches a strict `npm run X` the generator emits. --if-present
// invocations are deliberately optional and do not count.
var npmRunHook = regexp.MustCompile(`cd ([^ ]+) && npm run ([a-z][a-z:._-]*)`)

func unresolvedNpmScripts(root, generated string) []string {
	var missing []string
	seen := map[string]bool{}

	for _, match := range npmRunHook.FindAllStringSubmatch(generated, -1) {
		dir, script := match[1], match[2]
		if key := dir + ":" + script; seen[key] {
			continue
		} else {
			seen[key] = true
		}

		hook := fmt.Sprintf("a hook runs `npm run %s` in %s", script, dir)
		data, err := os.ReadFile(filepath.Join(root, dir, "package.json"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, hook+", which has no package.json; expected one declaring that script")
			continue
		case err != nil:
			missing = append(missing, hook+", whose package.json could not be read: "+err.Error())
			continue
		}
		var manifest struct {
			Scripts map[string]string `json:"scripts"`
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			missing = append(missing, hook+", whose package.json could not be parsed: "+err.Error())
			continue
		}
		if _, ok := manifest.Scripts[script]; !ok {
			missing = append(missing, fmt.Sprintf("%s, whose package.json has no %q script; expected that script", hook, script))
		}
	}
	return missing
}

// validateConfig returns pre-commit's complaint about a config, or "" when it
// accepts it. The error means that pre-commit never judged it.
func validateConfig(ctx context.Context, generated string) (string, error) {
	return memoValidation("pre-commit", generated, func() (string, error) {
		dir, err := os.MkdirTemp("", "forge-precommit-")
		if err != nil {
			return "", err
		}
		defer func() { _ = os.RemoveAll(dir) }()

		path := filepath.Join(dir, precommit.ConfigPath)
		if err := os.WriteFile(path, []byte(generated), 0o644); err != nil {
			return "", err
		}
		complaint, err := runValidator(ctx, dir, "pre-commit", "validate-config", path)
		if complaint == "" || err != nil {
			return complaint, err
		}
		return preCommitReason(complaint), nil
	})
}

// preCommitReason is the one line of pre-commit's output that says why it
// refused, such as `At key: rev: Expected string got int`.
//
// A config error opens with `==> File <path>` and ends on the key and the
// reason, so the first line names only a file. For validate-config that file is
// a temporary copy, gone once the check returns. Any other failure is a line
// opening `An error has occurred` or `An unexpected error has occurred`, after
// whatever pre-commit was doing when it failed.
func preCommitReason(output string) string {
	var key, failure, first string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "=====> "):
			reason := strings.TrimPrefix(line, "=====> ")
			if key == "" {
				return reason
			}
			return key + ": " + reason
		case strings.HasPrefix(line, "==> At "):
			key = strings.TrimPrefix(line, "==> ")
		case failure == "" && (strings.HasPrefix(line, "An error has occurred: ") ||
			strings.HasPrefix(line, "An unexpected error has occurred: ")):
			failure = line
		}
		if first == "" {
			first = line
		}
	}
	if failure != "" {
		return failure
	}
	return first
}

func (PreCommit) Diff(_ reconcile.Target, observed reconcile.Observation) ([]reconcile.Change, error) {
	state, ok := observed.(preCommitState)
	if !ok {
		return nil, fmt.Errorf("precommit: unexpected observation %T", observed)
	}
	if !state.basis.applicable() {
		return state.blockers, nil
	}

	changes := state.blockers

	// An unmarked hook aborts the sync, so the config is not offered as an
	// automatic repair while one is outstanding — the plan would otherwise
	// promise a write that Perform refuses.
	if !hasItem(state.blockers, precommit.ConfigPath) {
		if change, drifted := state.config.change(); drifted {
			changes = append(changes, change)
		}
	}

	// Writes first, retractions after. apply performs them in this order, so a
	// run interrupted between the two leaves the superseded config still on
	// disk and still in force — which is the state the repo was already in,
	// rather than a repo with no config for that tool at all.
	for _, file := range state.configs {
		if file.retracting() {
			continue
		}
		if change, drifted := file.change(); drifted {
			changes = append(changes, change)
		}
	}
	for _, file := range state.configs {
		if !file.retracting() {
			continue
		}
		if change, drifted := file.change(); drifted {
			changes = append(changes, change)
		}
	}

	// Missing either way, because the hook is genuinely absent. Who may fix it
	// is what the basis decides: a declaration authorizes the install, a stamp
	// authorizes correcting what forge wrote and nothing more. ByHand keeps it
	// out of plan and unreachable from Apply while check still names it.
	for _, stage := range state.missingHooks {
		change := reconcile.Change{
			Item:    ".git/hooks/" + stage,
			Verdict: reconcile.Missing,
			Repair:  reconcile.Automatic,
			Detail:  fmt.Sprintf("missing git hook: .git/hooks/%s, which the %s hooks in %s need", stage, stage, precommit.ConfigPath),
		}
		if state.basis == byStamp {
			change.Repair = reconcile.ByHand
			change.Advice = fmt.Sprintf("run `pre-commit install -t %s`, or declare the repo's toolchain in the registry so apply installs it", stage)
		}
		changes = append(changes, change)
	}

	return changes, nil
}

func (p PreCommit) Perform(ctx context.Context, t reconcile.Target, change reconcile.Change) (reconcile.Outcome, error) {
	observed, err := p.Observe(ctx, t)
	if err != nil {
		return reconcile.Outcome{}, err
	}
	state := observed.(preCommitState)

	if strings.HasPrefix(change.Item, ".git/hooks/") {
		return installHooks(ctx, t.Repo.Path, state.missingHooks, change)
	}

	if change.Item == precommit.ConfigPath {
		if hasItem(state.blockers, precommit.ConfigPath) {
			return reconcile.Outcome{Change: change, Status: reconcile.Refused, Message: "an unmarked custom hook appeared since the plan"}, nil
		}
		return writeIfStale(t.Repo.Path, state.config, change)
	}

	for _, file := range state.configs {
		if file.rel != change.Item {
			continue
		}
		if hasItem(state.blockers, file.rel) {
			return reconcile.Outcome{
				Change: change, Status: reconcile.Refused,
				Message: "a hand-written " + file.rel + " appeared since the plan",
			}, nil
		}
		// Checked before the write, because an empty want is exactly what a
		// retraction has and writeIfStale would read it as a file to blank.
		if file.retracting() {
			if !replacementInPlace(t.Repo.Path, state, file.rel) {
				return reconcile.Outcome{
					Change: change, Status: reconcile.Refused,
					Message: "the config that replaces " + file.rel + " is not on disk, so removing it " +
						"would leave the repo with no config for that tool",
				}, nil
			}
			if err := removeGenerated(t.Repo.Path, file); err != nil {
				return reconcile.Outcome{}, err
			}
			return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "removed " + file.rel}, nil
		}
		return writeIfStale(t.Repo.Path, file, change)
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Refused, Message: "not part of the standard"}, nil
}

func writeIfStale(root string, file generatedFile, change reconcile.Change) (reconcile.Outcome, error) {
	if file.matches() {
		return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
	}
	if err := writeGenerated(root, file); err != nil {
		return reconcile.Outcome{}, err
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "wrote " + file.rel}, nil
}

// installHooks installs every missing stage at once. `pre-commit install` is not
// per-stage cheap, and the stages are decided by one config, so the first
// change of a batch carries its siblings and they report Skipped.
func installHooks(ctx context.Context, root string, missing []string, change reconcile.Change) (reconcile.Outcome, error) {
	if !slices.Contains(missing, strings.TrimPrefix(change.Item, ".git/hooks/")) {
		return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already installed"}, nil
	}

	args := []string{"install", "--install-hooks"}
	for _, name := range missing {
		args = append(args, "-t", name)
	}
	if _, err := runIn(ctx, root, "pre-commit", args...); err != nil {
		return reconcile.Outcome{Change: change, Status: reconcile.Failed, Message: "pre-commit install: " + preCommitReason(err.Error())}, nil
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "installed"}, nil
}

// shebangScripts is every tracked file the generated Python hooks would skip:
// no extension, and a shebang running Python through something identify does not
// recognize as a Python interpreter.
//
// Detected rather than declared, against this repo's usual direction and for the
// reason ReleaseGatesOnValidate detects its trigger. The failure being prevented
// is a new app landing beside the existing ones and nobody remembering to
// declare it, which is the same silent gap the block closes — a registry key
// cannot prevent that, and reading a first line cannot get it wrong. The scan
// re-derives on every generate, so adding or renaming an app fixes the config by
// itself and the drift shows up as an ordinary pending change.
//
// git's index is the enumeration. An unversioned target has no bounded one, and
// a maintained directory can be a home directory — walking it on every check is
// not a cost this finding is worth, so those targets return nothing.
//
// A listing git could not give is an error rather than no scripts. Read as
// none, it would generate a config without the script hooks, and apply would
// write that over one that has them.
func shebangScripts(ctx context.Context, t reconcile.Target) ([]string, error) {
	if !t.Versioned() {
		return nil, nil
	}
	files, err := trackedFiles(ctx, t)
	if err != nil {
		return nil, err
	}

	var scripts []string
	for _, f := range files {
		if filepath.Ext(f.path) != "" {
			continue
		}
		firstLine := firstLineOf(t.Path(f.path))
		if precommit.UntaggedPythonScript(f.path, firstLine) {
			scripts = append(scripts, f.path)
		}
	}
	slices.Sort(scripts)
	return scripts, nil
}

// firstLineOf reads only far enough to hold a shebang, so the scan costs one
// short read per extensionless file rather than one whole file.
func firstLineOf(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()

	buf := make([]byte, 256)
	n, _ := file.Read(buf)
	line, _, _ := strings.Cut(string(buf[:n]), "\n")
	return strings.TrimRight(line, "\r")
}

// markOf is the marker on template's first line, which is the one a file at
// its path carries.
func markOf(template string) string {
	if strings.HasPrefix(template, managedMarkJSON5) {
		return managedMarkJSON5
	}
	return managedMark
}
