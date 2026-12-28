package dies

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// plannedItems is what a plan would change, by item, for readable assertions.
func plannedItems(measured reconcile.Measurement) []string {
	var items []string
	for _, change := range measured.Fold(reconcile.LensPlan).Changes {
		items = append(items, change.Item)
	}
	return items
}

func TestPreCommitDeploysTheConfigsItsDeclaredStacksNeed(t *testing.T) {
	cases := map[string]struct {
		stacks  []string
		want    []string
		notWant []string
	}{
		"go":      {stacks: []string{"go"}, want: []string{".golangci.yml"}, notWant: []string{".prettierrc.yaml"}},
		"vue":     {stacks: []string{"vue"}, want: []string{".prettierrc.yaml"}, notWant: []string{".golangci.yml"}},
		"generic": {stacks: []string{"python"}, want: []string{".markdownlint.yaml", ".editorconfig", ".shellcheckrc"}, notWant: []string{".golangci.yml", ".prettierrc.yaml"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			target := fixture(t, stacks(tc.stacks...), nil)

			items := plannedItems(reconcile.Assess(ctx, target, PreCommit{}))

			for _, want := range tc.want {
				if !has(items, want) {
					t.Errorf("plan does not deploy %s: %v", want, items)
				}
			}
			for _, notWant := range tc.notWant {
				if has(items, notWant) {
					t.Errorf("plan deploys %s to a repo that declares no such stack", notWant)
				}
			}
		})
	}
}

func TestPreCommitApplyThenPlanIsClean(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("go"), nil)

	applyAll(t, target, PreCommit{})

	items := plannedItems(reconcile.Assess(ctx, target, PreCommit{}))
	// The fixture's hook stubs stand for installed git hooks, so none is pending.
	if len(items) != 0 {
		t.Errorf("a second look would still change %v", items)
	}
}

// pre-commit runs a local hook's entry only where it is executable, and the
// next look has to read forge's own script back as its own rather than as a
// hand-written copy. A hand-started release whose head commit leaves the
// document alone runs the hook too, so the hook runs on every run.
func TestPreCommitWritesTheOpenAPIScriptExecutableAndReadsItBackAsCurrent(t *testing.T) {
	ctx := t.Context()
	declared := stacks("go")
	declared.OpenAPISpecs = []config.OpenAPISpec{{Path: "openapi.json", ReleaseTags: "client/v*"}}
	target := fixture(t, declared, nil)

	applyAll(t, target, PreCommit{})

	info, err := os.Stat(target.Path(precommit.OpenAPIBreakingScript))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("%s is written %v; expected 0755", precommit.OpenAPIBreakingScript, info.Mode().Perm())
	}
	written, err := os.ReadFile(target.Path(precommit.ConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"entry: " + precommit.OpenAPIBreakingScript, `args: ["--spec", "openapi.json", "--release-tags", "client/v*"]`, "always_run: true"} {
		if !strings.Contains(string(written), want) {
			t.Errorf("the config lacks %q:\n%s", want, written)
		}
	}
	if items := plannedItems(reconcile.Assess(ctx, target, PreCommit{})); len(items) != 0 {
		t.Errorf("a second look would still change %v", items)
	}
}

// Unmarked hooks abort a real sync rather than being destroyed. The fix is
// adding markers, not letting the sync take them.
func TestPreCommitReportsUnmarkedHooksAsByHandAndOffersNoWrite(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("go"), map[string]string{
		".pre-commit-config.yaml": strings.Join([]string{
			"# forge-toolchain: 1",
			"repos:",
			"  - repo: local",
			"    hooks:",
			"      - id: my-bespoke-check",
			"        name: my bespoke check",
			"        entry: ./check.sh",
			"        language: system",
			"",
		}, "\n"),
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var found bool
	for _, change := range measured.Changes {
		if change.Item == precommit.ConfigPath {
			found = true
			if change.Repair != reconcile.ByHand {
				t.Errorf("repair = %q, want by_hand — a sync must not delete it", change.Repair)
			}
		}
	}
	if !found {
		t.Fatalf("an unmarked hook was not reported: %v", measured.Changes)
	}

	// And the config must not also be offered as an automatic rewrite, or the
	// plan promises a write Perform would refuse.
	for _, change := range measured.Fold(reconcile.LensPlan).Changes {
		if change.Item == precommit.ConfigPath {
			t.Error("plan offers to rewrite a config whose custom hooks would be lost")
		}
	}
}

func TestPreCommitPreservesMarkedCustomHooks(t *testing.T) {
	custom := "# > custom:after:all - our own check\n" +
		"  - repo: local\n    hooks:\n      - id: my-bespoke-check\n" +
		"        name: my bespoke check\n        entry: ./check.sh\n        language: system\n"

	target := fixture(t, stacks("go"), map[string]string{
		".pre-commit-config.yaml": "# forge-toolchain: 1\nrepos:\n" + custom,
	})

	applyAll(t, target, PreCommit{})

	if got := readFile(t, target.Path(precommit.ConfigPath)); !strings.Contains(got, "my-bespoke-check") {
		t.Errorf("the marked custom hook was destroyed:\n%s", got)
	}
}

// A repo's shellcheck exception is declared in the registry with its reason,
// and lands below the shared config rather than editing it.
func TestPreCommitAppendsDeclaredShellcheckExceptions(t *testing.T) {
	target := fixture(t, stacks("go"), nil)
	target.Repo.Toolchain.ShellcheckDisable = append(target.Repo.Toolchain.ShellcheckDisable,
		shellcheckException("SC2029", "every deploy script here builds a remote command from local variables"))

	applyAll(t, target, PreCommit{})

	got := readFile(t, target.Path(".shellcheckrc"))
	if !strings.Contains(got, "disable=SC2029") {
		t.Errorf("the declared exception is missing:\n%s", got)
	}
	if !strings.Contains(got, "remote command from local variables") {
		t.Errorf("the exception landed without its reason:\n%s", got)
	}
}

// The channel is the declaration's, so a Rust release is one edit there rather
// than one per repo.
func TestARustRepoIsGivenTheDeclaredToolchain(t *testing.T) {
	target := fixture(t, stacks("rust"), nil)
	target.Assets.Manifest.Languages = map[string]toolchain.Language{
		"rust": {Floor: "fixture-floor", Toolchain: "fixture-rust"},
	}

	applyAll(t, target, PreCommit{})

	if got := readFile(t, target.Path("rust-toolchain.toml")); !strings.Contains(got, `channel = "fixture-rust"`) {
		t.Errorf("the declared toolchain is not the channel:\n%s", got)
	}
}

// A channel rustup cannot resolve fails every cargo call in the repo, so a
// declaration pinning no Rust toolchain refuses the repo rather than ship one.
func TestARustRepoIsRefusedWhenTheDeclarationPinsNoToolchain(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("rust"), nil)
	target.Assets.Manifest.Languages = map[string]toolchain.Language{"rust": {Floor: "fixture-floor"}}

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if !strings.Contains(measured.Refusal, "languages.rust.toolchain") {
		t.Errorf("refusal = %q, want one naming languages.rust.toolchain", measured.Refusal)
	}
}

// A config can be schema-valid and still fail on the first commit.
func TestPreCommitReportsAnNpmScriptTheHookWouldCall(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("vue"), map[string]string{
		"package.json": `{"name":"fixture","scripts":{}}`,
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var found bool
	for _, change := range measured.Changes {
		if strings.Contains(change.Detail, "npm run lint:fix") {
			found = true
			if change.Repair != reconcile.ByHand {
				t.Errorf("repair = %q, want by_hand", change.Repair)
			}
		}
	}
	if !found {
		t.Errorf("a hook calling a script package.json does not declare was not reported: %v", measured.Changes)
	}
}

func TestPreCommitReadsWithoutWriting(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("go", "python"), map[string]string{"pyproject.toml": "[project]\nname = \"x\"\n"})
	before := snapshot(t, sandbox(target))

	reconcile.Assess(ctx, target, PreCommit{})

	if after := snapshot(t, sandbox(target)); len(before) != len(after) {
		t.Errorf("observe created files: %v", keysOf(after))
	}
}

func TestPreCommitIgnoresARepoDeclaringNoToolchain(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, nil)

	if measured := reconcile.Assess(ctx, target, PreCommit{}); len(measured.Changes) != 0 {
		t.Errorf("changes = %v, want none", measured.Changes)
	}
}

// The fixture installs only the stages the blocks use, so what is left to
// install is what the custom section names. git has no hook for manual.
func TestPreCommitInstallsTheStagesACustomHookNames(t *testing.T) {
	custom := "# > custom:after:all - our own hooks\n" +
		"  - repo: local\n    hooks:\n" +
		"      - id: collect\n        name: collect\n        entry: \"true\"\n        language: system\n" +
		"        stages: [post-commit, manual]\n" +
		"      - id: suite\n        name: suite\n        entry: \"true\"\n        language: system\n" +
		"        stages:\n          - pre-push\n"
	target := fixture(t, stacks("shell"), map[string]string{precommit.ConfigPath: strandedStamp + "\n" + custom})

	var installs []string
	for _, item := range plannedItems(reconcile.Assess(t.Context(), target, PreCommit{})) {
		if stage, ok := strings.CutPrefix(item, ".git/hooks/"); ok {
			installs = append(installs, stage)
		}
	}

	if want := []string{"post-commit", "pre-push"}; !slices.Equal(installs, want) {
		t.Errorf("plan installs %v, want %v", installs, want)
	}
}

func TestUnexpandedPlaceholderIgnoresActionsSyntax(t *testing.T) {
	if unexpandedPlaceholder("run: echo ${{ github.sha }}") {
		t.Error("GitHub Actions syntax read as a failed substitution")
	}
	if !unexpandedPlaceholder("working-directory: {{dir}}") {
		t.Error("a real generator placeholder was not caught")
	}
}

func TestPreCommitPerformRefusesAnItemNoLongerInTheStandard(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("go"), nil)

	outcome, err := PreCommit{}.Perform(ctx, target, reconcile.Change{
		Item: ".retired-config", Verdict: reconcile.Missing, Repair: reconcile.Automatic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Status != reconcile.Refused {
		t.Errorf("status = %q, want refused", outcome.Status)
	}
	if _, err := os.Stat(target.Path(".retired-config")); err == nil {
		t.Error("a refused change still wrote a file")
	}
}

// The `# forge-toolchain:` prefix is the whole of what this fixture pins,
// because it is the whole of what maintained reads. The digit after it is inert
// — any number leaves every test in this file passing.
const strandedStamp = "# forge-toolchain: 11\nfail_fast: true\ndefault_stages: [pre-commit]\nrepos: []\n"

func TestPrecommitMaintainsARepoItStampedButDoesNotTrack(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, map[string]string{precommit.ConfigPath: strandedStamp})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if len(measured.Changes) == 0 {
		t.Fatalf("summary = %q, want the stale files reported", measured.Summary)
	}
	var items []string
	for _, c := range measured.Changes {
		items = append(items, c.Item)
	}
	// The three generic tool configs plus the config itself. A stack the registry
	// does not name is not guessed at, so nothing go- or vue-shaped appears.
	for _, want := range []string{precommit.ConfigPath, ".editorconfig", ".shellcheckrc", ".markdownlint.yaml"} {
		if !slices.Contains(items, want) {
			t.Errorf("no change for %s; got %v", want, items)
		}
	}
	for _, unwanted := range []string{".golangci.yml", ".prettierrc.yaml"} {
		if slices.Contains(items, unwanted) {
			t.Errorf("%s was generated for a repo declaring no components: %v", unwanted, items)
		}
	}
}

// Without a stamp there is no file forge wrote, so there is nothing to maintain
// and first deployment stays gated on the declaration. This is what keeps
// runner.ActiveRepos' reasoning intact: naming an untouched repo with -F still
// writes nothing into it.
func TestPrecommitLeavesARepoItNeverWroteTo(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, nil)

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if len(measured.Changes) != 0 {
		t.Errorf("changes = %v, want none for a repo forge has never written to", measured.Changes)
	}
	if measured.Summary != unmaintained.reason() {
		t.Errorf("summary = %q, want it to say why", measured.Summary)
	}
}

// The two not-applicable states have opposite remedies, so they cannot share a
// sentence. Declaring the first repo deploys the standard files. Declaring the
// second deploys nothing and surfaces its unmarked hooks instead.
func TestPrecommitSaysWhichOfTheTwoReasonsItIs(t *testing.T) {
	ctx := t.Context()
	never := reconcile.Assess(ctx, fixture(t, nil, nil), PreCommit{})
	unstamped := reconcile.Assess(ctx,
		fixture(t, nil, map[string]string{precommit.ConfigPath: "repos:\n  - repo: local\n    hooks: []\n"}),
		PreCommit{})

	if never.Summary == unstamped.Summary {
		t.Fatalf("both states report %q, so a reader cannot tell which remedy applies", never.Summary)
	}
	if !strings.Contains(unstamped.Summary, stampMark) {
		t.Errorf("summary = %q, want it to name the missing stamp", unstamped.Summary)
	}
}

// A hand-written config is not forge's to maintain, whatever else is true. The
// stamp is the only thing separating the two, so its absence has to be enough
// on its own.
func TestPrecommitLeavesAnUnstampedConfigAlone(t *testing.T) {
	ctx := t.Context()
	handWritten := "repos:\n  - repo: local\n    hooks: []\n"
	target := fixture(t, nil, map[string]string{precommit.ConfigPath: handWritten})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if len(measured.Changes) != 0 {
		t.Errorf("changes = %v, want none for a config forge did not write", measured.Changes)
	}
}

// A stamp says forge wrote these files. It says nothing about hooks forge never
// installed, and installing them would put a commit gate on a repo nobody works
// in and build every hook environment its frozen config names.
func TestPrecommitDoesNotInstallHooksInARepoItOnlyStamped(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, map[string]string{precommit.ConfigPath: strandedStamp})
	for _, stage := range blockStages {
		if err := os.Remove(target.Path(".git", "hooks", stage)); err != nil {
			t.Fatalf("remove hook %s: %s", stage, err)
		}
	}

	measured := reconcile.Assess(ctx, target, PreCommit{})

	// The positive half: the die did run, so "no install offered" is not "no
	// run".
	if len(measured.Changes) == 0 {
		t.Fatalf("the die reported nothing at all: %q", measured.Summary)
	}
	for _, c := range measured.Changes {
		if strings.HasPrefix(c.Item, ".git/hooks/") && c.Actionable() {
			t.Errorf("would install %s into a repo it only stamped", c.Item)
		}
	}
}

// A linked worktree's .git is a file, and its hooks are the main checkout's.
// Read from .git/hooks, every stage reads uninstalled and never converges.
func TestPrecommitFindsTheHooksOfALinkedWorktree(t *testing.T) {
	ctx := t.Context()
	checkout := fixture(t, stacks("shell"), map[string]string{"README.md": "# fixture\n"})
	initRepo(t, checkout, "main")
	linked := filepath.Join(t.TempDir(), "linked")
	if _, err := runIn(ctx, checkout.Repo.Path, "git", "worktree", "add", "-q", "-b", "sweep", linked); err != nil {
		t.Fatalf("git worktree add: %s", err)
	}

	target := checkout
	target.Repo.Path = linked
	config := "default_stages: [" + strings.Join(blockStages, ", ") + "]\n"
	if missing := uninstalledHooks(ctx, target, config); len(missing) != 0 {
		t.Errorf("the worktree reports %v uninstalled, and the main checkout holds all of them", missing)
	}
}

// The same fixture with a declaration still reports the missing hooks, which is
// what makes the assertion above a narrowing rather than a removal.
func TestPrecommitStillInstallsHooksWhereTheRegistryDeclaresTheRepo(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("shell"), map[string]string{precommit.ConfigPath: strandedStamp})
	for _, stage := range blockStages {
		if err := os.Remove(target.Path(".git", "hooks", stage)); err != nil {
			t.Fatalf("remove hook %s: %s", stage, err)
		}
	}

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var hooks int
	for _, c := range measured.Changes {
		if strings.HasPrefix(c.Item, ".git/hooks/") {
			hooks++
		}
	}
	if hooks == 0 {
		t.Errorf("a declared repo lost its hook installation: %v", measured.Changes)
	}
}

// A stamped repo's config names hook stages, and forge does not install them
// there. Dropping the finding as well let apply write that config and plan then
// report converged over a broken state — a commit gate declared in the config
// and absent from .git/hooks.
func TestPrecommitReportsUninstalledHooksItMayNotInstallInAStampedRepo(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, map[string]string{precommit.ConfigPath: strandedStamp})
	for _, stage := range blockStages {
		if err := os.Remove(target.Path(".git", "hooks", stage)); err != nil {
			t.Fatalf("remove hook %s: %s", stage, err)
		}
	}

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var reported []string
	for _, c := range measured.Changes {
		if !strings.HasPrefix(c.Item, ".git/hooks/") {
			continue
		}
		reported = append(reported, c.Item)
		if c.Actionable() {
			t.Errorf("%s is actionable, so apply would install a hook the stamp does not authorize", c.Item)
		}
		if c.Repair != reconcile.ByHand {
			t.Errorf("%s repair = %q, want by_hand", c.Item, c.Repair)
		}
	}
	if len(reported) == 0 {
		t.Fatalf("no uninstalled hook was reported at all: %v", measured.Changes)
	}

	// check is the verb that has to carry it. plan must stay silent, because
	// apply has nothing it can do here.
	if got := measured.Fold(reconcile.LensCheck).Changes; len(got) == 0 {
		t.Error("check reported nothing, so the state is invisible at exit 3")
	}
	for _, c := range measured.Fold(reconcile.LensPlan).Changes {
		if strings.HasPrefix(c.Item, ".git/hooks/") {
			t.Errorf("plan offers to install %s", c.Item)
		}
	}
}

// The stamp authorizing four files lives in one of them. Deleting that one
// returned the other three to unreachable-and-converged, which is the state this
// die exists to end.
func TestPrecommitReportsToolConfigsStrandedByADeletedConfig(t *testing.T) {
	generic := map[string]string{
		".editorconfig":      "root = true\n",
		".shellcheckrc":      "disable=SC1091\n",
		".markdownlint.yaml": "{}\n",
	}
	target := fixture(t, nil, generic)
	assertStrandedReported(t, target, generic)
}

// Almost every repo still holds a superseded spelling, so a finding that looks
// only for the name forge writes now would go silent across the whole portfolio
// — which is the state the finding exists to catch.
func TestPrecommitReportsStrandedConfigsUnderASupersededSpelling(t *testing.T) {
	generic := map[string]string{
		".editorconfig":      "root = true\n",
		".shellcheckrc":      "disable=SC1091\n",
		".markdownlint.json": "{}\n",
	}
	target := fixture(t, nil, generic)
	assertStrandedReported(t, target, generic)
}

func assertStrandedReported(t *testing.T, target reconcile.Target, generic map[string]string) {
	ctx := t.Context()
	t.Helper()

	measured := reconcile.Assess(ctx, target, PreCommit{})

	reported := map[string]reconcile.Change{}
	for _, c := range measured.Changes {
		reported[c.Item] = c
	}
	for rel := range generic {
		change, ok := reported[rel]
		if !ok {
			t.Errorf("%s sits stale and unreported: %v", rel, measured.Changes)
			continue
		}
		if change.Actionable() {
			t.Errorf("%s is actionable, so apply would take a file forge cannot prove it wrote", rel)
		}
	}

	// check is where it has to land, and apply must still have nothing to do.
	if len(measured.Fold(reconcile.LensCheck).Changes) == 0 {
		t.Error("check reported nothing, so the state stays invisible at exit 3")
	}
	planned := measured.Fold(reconcile.LensPlan)
	if len(planned.Changes) != 0 {
		t.Errorf("plan offers %v, but forge may not touch these", planned.Changes)
	}
	// Nothing was written, and nothing was removed.
	for rel, want := range generic {
		data, err := os.ReadFile(target.Path(rel))
		if err != nil || string(data) != want {
			t.Errorf("%s was modified or removed by a read verb", rel)
		}
	}
}

// A repo keeping its own .editorconfig is not one forge deployed to. All three
// or nothing is the discriminator, so a partial set says nothing.
func TestPrecommitStaysQuietAboutAnEditorconfigItDidNotDeploy(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, nil, map[string]string{".editorconfig": "root = true\n"})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if len(measured.Changes) != 0 {
		t.Errorf("changes = %v, want none for one file forge cannot claim", measured.Changes)
	}
}

// Every file forge deploys whole has to carry the marker, or handWritten cannot
// answer for it and the guard is decoration. This is what stops a ninth tool
// config arriving without one.
func TestEveryDeployedToolConfigCarriesTheManagedMarker(t *testing.T) {
	assets := fixture(t, nil, nil).Assets

	for _, tool := range precommit.ToolConfigs {
		content, err := fs.ReadFile(assets.PreCommit, tool.Asset)
		if err != nil {
			t.Errorf("%s: %s", tool.Asset, err)
			continue
		}
		if !strings.HasPrefix(string(content), markOf(string(content))) {
			first, _, _ := strings.Cut(string(content), "\n")
			t.Errorf("%s deploys to %s without %q or %q on its first line; got %q",
				tool.Asset, tool.Rel, managedMark, managedMarkJSON5, first)
		}
	}
}

// Every YAML config forge deploys is either ignored by prettier or left
// unchanged by it. Failing both means two writers on one file with no fixed
// point: prettier reshapes it, forge writes it back, and the repo drifts on
// every run of either.
//
// A disjunction because the ignore list and the formatter's own behavior are
// two ways to satisfy the same property, and the release that marks these files
// deliberately does not change the ignore list. Without this the second half
// rests on one measurement taken once against one prettier version.
func TestNoDeployedYAMLConfigIsBothUnignoredAndReformattedByPrettier(t *testing.T) {
	ctx := t.Context()
	if _, err := exec.LookPath("prettier"); err != nil {
		t.Skip("prettier is not installed, so its formatting cannot be measured here")
	}
	assets := fixture(t, nil, nil).Assets

	ignoreList, err := fs.ReadFile(assets.PreCommit, "configs/prettierignore.txt")
	if err != nil {
		t.Fatal(err)
	}
	ignored := strings.Split(string(ignoreList), "\n")

	for _, tool := range precommit.ToolConfigs {
		if !strings.HasSuffix(tool.Rel, ".yaml") && !strings.HasSuffix(tool.Rel, ".yml") {
			continue
		}
		if slices.Contains(ignored, tool.Rel) {
			continue
		}

		content, err := fs.ReadFile(assets.PreCommit, tool.Asset)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		path := filepath.Join(dir, filepath.Base(tool.Rel))
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := runIn(ctx, dir, "prettier", "--write", path); err != nil {
			t.Fatalf("%s: %s", tool.Rel, err)
		}

		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(content) {
			t.Errorf("%s is not in the prettierignore and prettier rewrites it, so prettier and "+
				"forge would each undo the other on every run", tool.Rel)
		}
	}
}

// The whole point of the marker: a config a person wrote is reported and left
// where it is, rather than replaced by the template.
func TestPrecommitRefusesToOverwriteAHandWrittenToolConfig(t *testing.T) {
	ctx := t.Context()
	mine := "root = true\n\n[*]\nindent_size = 8\n"
	target := fixture(t, stacks("shell"), map[string]string{".editorconfig": mine})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var found bool
	for _, c := range measured.Changes {
		if c.Item != ".editorconfig" {
			continue
		}
		found = true
		if c.Actionable() {
			t.Error(".editorconfig is actionable, so apply would overwrite a file a person wrote")
		}
	}
	if !found {
		t.Fatalf("a hand-written .editorconfig was not reported: %v", measured.Changes)
	}

	applyAll(t, target, PreCommit{})
	if got := readFile(t, target.Path(".editorconfig")); got != mine {
		t.Errorf("apply rewrote a hand-written file:\n%s", got)
	}
}

// Every managed file in the portfolio predates the marker, so the guard has to
// recognize forge's own earlier output or its first run reports every repo and
// maintains none. The 30 .editorconfig files that differ from the template
// differ by a rewritten comment paragraph with every key identical, which is
// the shape this adopts.
func TestPrecommitAdoptsItsOwnOutputThatDiffersOnlyInComments(t *testing.T) {
	target := fixture(t, stacks("shell"), nil)
	applyAll(t, target, PreCommit{})

	// Put it back the way an older template left it: same keys, different prose.
	deployed := readFile(t, target.Path(".editorconfig"))
	legacy := "# An older run wrote this comment.\n"
	for _, line := range strings.Split(deployed, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			legacy += line + "\n"
		}
	}
	if err := os.WriteFile(target.Path(".editorconfig"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}

	applyAll(t, target, PreCommit{})

	if got := readFile(t, target.Path(".editorconfig")); !strings.HasPrefix(got, managedMark) {
		t.Errorf("forge did not adopt its own earlier output:\n%s", got)
	}
}

// The counterpart, and what keeps the adoption above from being a license to
// overwrite anything: a changed setting is not a rewritten comment.
func TestPrecommitWillNotAdoptAFileWhoseSettingsDiffer(t *testing.T) {
	target := fixture(t, stacks("shell"), nil)
	applyAll(t, target, PreCommit{})

	edited := strings.Replace(readFile(t, target.Path(".editorconfig")), managedMark+"\n", "", 1)
	edited = strings.Replace(edited, "indent_size = 2", "indent_size = 8", 1)
	if err := os.WriteFile(target.Path(".editorconfig"), []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	applyAll(t, target, PreCommit{})

	if got := readFile(t, target.Path(".editorconfig")); !strings.Contains(got, "indent_size = 8") {
		t.Errorf("apply overwrote a file whose settings someone had changed:\n%s", got)
	}
}

// An absent file is not hand-written, so first deployment is untouched by the
// guard. Without this the guard would read "nothing there" as "not forge's".
func TestPrecommitStillDeploysAToolConfigThatIsNotThereYet(t *testing.T) {
	target := fixture(t, stacks("shell"), nil)

	applyAll(t, target, PreCommit{})

	if got := readFile(t, target.Path(".editorconfig")); !strings.HasPrefix(got, managedMark) {
		t.Errorf(".editorconfig was not deployed with its marker:\n%s", got)
	}
}

// markdownlint prefers .markdownlint.json over the spelling forge now writes, so
// leaving one behind would keep it in force and forge's file unread. It is
// removable because the same content lands at the new path in the same run.
func TestPrecommitRemovesASupersededSpellingCarryingTheSameConfig(t *testing.T) {
	sameContent := standardMarkdownlintAsJSON(t)
	target := fixture(t, stacks("shell"), map[string]string{".markdownlint.json": sameContent})

	applyAll(t, target, PreCommit{})

	if _, err := os.Stat(target.Path(".markdownlint.json")); err == nil {
		t.Error("the superseded spelling is still there, so it is still the one in force")
	}
	if got := readFile(t, target.Path(".markdownlint.yaml")); !strings.HasPrefix(got, managedMark) {
		t.Errorf(".markdownlint.yaml was not written:\n%s", got)
	}
}

// The removal is justified only by the same content landing at the new path in
// the same run. apply continues past a failed change, so a write that failed
// and a removal that succeeded would leave the repo with no config at all.
func TestPrecommitKeepsTheSupersededSpellingWhenTheReplacementIsNotThere(t *testing.T) {
	ctx := t.Context()
	sameContent := standardMarkdownlintAsJSON(t)
	target := fixture(t, stacks("shell"), map[string]string{".markdownlint.json": sameContent})

	// A directory at the new path is what a failed write leaves behind.
	if err := os.MkdirAll(target.Path(".markdownlint.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}

	outcome, err := PreCommit{}.Perform(ctx, target, reconcile.Change{
		Item: ".markdownlint.json", Verdict: reconcile.Stale, Repair: reconcile.Automatic,
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Status != reconcile.Refused {
		t.Errorf("status = %q, want refused", outcome.Status)
	}
	if _, err := os.Stat(target.Path(".markdownlint.json")); err != nil {
		t.Error("the only config the repo had was removed after its replacement failed to land")
	}
}

// Both tools search an ordered list of filenames, so a spelling ranked above the
// one forge writes governs even when forge's file is present and current.
func TestPrecommitReachesASpellingRankedAboveTheOneItWrites(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("vue"), map[string]string{
		"package.json":  `{"name":"fixture","scripts":{"lint:fix":"x","typecheck":"x"}}`,
		".prettierrc":   "semi: true\n",
		"src/index.mjs": "export const x = 1\n",
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var found bool
	for _, c := range measured.Changes {
		if c.Item == ".prettierrc" {
			found = true
		}
	}
	if !found {
		t.Errorf(".prettierrc outranks .prettierrc.yaml and was not reported: %v", measured.Changes)
	}
}

// JSONC carries // comments the YAML parser rejects, so forge cannot compare a
// superseded .markdownlint.jsonc with what it writes. It reports it and leaves it.
func TestPrecommitKeepsASupersededSpellingItCannotParse(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("shell"), map[string]string{
		".markdownlint.jsonc": "{\n  // markdownlint reads this; the YAML parser does not\n  \"default\": true\n}\n",
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	if !slices.ContainsFunc(measured.Changes, func(c reconcile.Change) bool { return c.Item == ".markdownlint.jsonc" }) {
		t.Fatalf("an unparsable superseded spelling was not reported: %v", measured.Changes)
	}

	applyAll(t, target, PreCommit{})
	if _, err := os.Stat(target.Path(".markdownlint.jsonc")); err != nil {
		t.Error("apply removed a file it could not read")
	}
}

// A superseded file whose content differs is a config someone changed, and it is
// the one the tool actually reads. Reported, never removed.
func TestPrecommitReportsASupersededSpellingThatDiffers(t *testing.T) {
	ctx := t.Context()
	target := fixture(t, stacks("shell"), map[string]string{
		".markdownlint.json": `{"default": true, "MD033": true, "MD013": 120}`,
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var found bool
	for _, c := range measured.Changes {
		if c.Item != ".markdownlint.json" {
			continue
		}
		found = true
		if c.Actionable() {
			t.Error("apply would delete a superseded config whose content nobody has reconciled")
		}
	}
	if !found {
		t.Fatalf("a differing .markdownlint.json was not reported: %v", measured.Changes)
	}

	applyAll(t, target, PreCommit{})
	if _, err := os.Stat(target.Path(".markdownlint.json")); err != nil {
		t.Error("apply removed a superseded config it was supposed to report")
	}
}

// The custom hook keeps its own rev whatever the declared one is, and without
// the report every verb calls the repo converged.
func TestACustomHookReplacingAStandardOneIsReportedAndTheConfigStillRegenerates(t *testing.T) {
	ctx := t.Context()
	custom := "# > custom:after:all - our refcheck\n" +
		"  - repo: https://github.com/datapointchris/refcheck\n    rev: v0.2.1\n    hooks:\n      - id: refcheck\n"
	target := fixture(t, stacks("go"), map[string]string{
		".pre-commit-config.yaml": "# forge-toolchain: 1\nrepos:\n" + custom,
	})

	measured := reconcile.Assess(ctx, target, PreCommit{})

	var reported bool
	for _, change := range measured.Fold(reconcile.LensCheck).Changes {
		reported = reported || (change.Item == "custom hook refcheck" && change.Repair == reconcile.ByHand)
	}
	if !reported {
		t.Errorf("the shadowed refcheck went unreported: %v", measured.Fold(reconcile.LensCheck).Changes)
	}
	if !slices.Contains(plannedItems(measured), precommit.ConfigPath) {
		t.Error("the finding stopped the config regenerating")
	}
}

func TestACustomHookOfItsOwnIdIsNotReported(t *testing.T) {
	ctx := t.Context()
	custom := "# > custom:after:all - our own check\n" +
		"  - repo: local\n    hooks:\n      - id: my-bespoke-check\n" +
		"        name: my bespoke check\n        entry: ./check.sh\n        language: system\n"
	target := fixture(t, stacks("go"), map[string]string{
		".pre-commit-config.yaml": "# forge-toolchain: 1\nrepos:\n" + custom,
	})

	for _, change := range reconcile.Assess(ctx, target, PreCommit{}).Fold(reconcile.LensCheck).Changes {
		if strings.HasPrefix(change.Item, "custom hook ") {
			t.Errorf("a hook no standard block defines was reported: %+v", change)
		}
	}
}

// standardMarkdownlintAsJSON is the deployed markdownlint config in the JSON
// spelling it supersedes, read from the asset so a new rule cannot leave the
// fixture describing a config forge does not deploy.
func standardMarkdownlintAsJSON(t *testing.T) string {
	t.Helper()
	data, err := fs.ReadFile(testAssets(t).PreCommit, "configs/markdownlint.yml")
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := yaml.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
