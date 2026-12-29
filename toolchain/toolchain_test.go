package toolchain

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func loadManifest(t *testing.T) *Toolchain {
	t.Helper()
	manifest, err := Load(os.DirFS("testdata"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return manifest
}

// A version written into a block is a copy of the pin that generation throws
// away, and the one a reader of the block believes. Every line a substitution
// rewrites must carry Pin instead. A release number in any other shape, such
// as an action's version input, is a copy no substitution updates at all.
func TestBlocksNameNoVersion(t *testing.T) {
	literal := regexp.MustCompile(`\bv?\d+\.\d+\.\d+\b`)
	versioned := []*regexp.Regexp{revLineRE, usesLineRE, goInstallRE, runtimeLineRE, binaryLineRE, uvxLineRE, uvxDatedRE, dependencyLineRE, literal}
	for _, dir := range []string{"../pre-commit/blocks", "../ci/blocks"} {
		err := fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(dir + "/" + path)
			if err != nil {
				return err
			}
			for n, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") || strings.Contains(line, Pin) {
					continue
				}
				for _, re := range versioned {
					if re.MatchString(line) {
						t.Errorf("%s/%s:%d names a version instead of %s: %s", dir, path, n+1, Pin, strings.TrimSpace(line))
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// The fixture has to fill every pin the real blocks carry, or a generator test
// is refused before it asserts anything.
func TestFixturePinsEveryBlock(t *testing.T) {
	manifest := loadManifest(t)
	for _, dir := range []string{"../pre-commit/blocks", "../ci/blocks"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			data, err := os.ReadFile(dir + "/" + entry.Name())
			if err != nil {
				t.Fatal(err)
			}
			if missing := Unpinned(manifest.ApplyAll(string(data))); len(missing) > 0 {
				t.Errorf("%s/%s: the fixture pins nothing for %v", dir, entry.Name(), missing)
			}
		}
	}
}

func TestUnpinnedNamesEachPinOnceByWhatItPins(t *testing.T) {
	hook := "  - repo: https://example.com/hook\n    rev: \"" + Pin + "\"\n    hooks:\n      - id: hook\n" +
		"        additional_dependencies:\n          - example.com/module/v2@" + Pin + "\n"
	got := Unpinned((&Toolchain{Version: 1}).ApplyRevs(hook + hook))
	want := []string{"https://example.com/hook", "example.com/module/v2"}
	if !slices.Equal(got, want) {
		t.Errorf("Unpinned = %v, want %v", got, want)
	}
}

// A bare name passes Unpinned, because no placeholder is left in it.
func TestFreshResolvesNamesEachPackageFetchedAtNoRelease(t *testing.T) {
	for line, want := range map[string][]string{
		`- run: uvx pre-commit run hook --all-files`:                               {"uvx pre-commit"},
		`uvx --python 3.13 pre-commit run "$hook" 2>&1 | tee "$output"`:            {"uvx pre-commit"},
		`uvx ruff@latest check .`:                                                  {"uvx ruff@latest"},
		`uvx ruff@0.0.1 check . && uvx codespell docs`:                             {"uvx codespell"},
		`uv run --with pytest pytest`:                                              {"--with pytest"},
		`uv run --no-project --with=twine>=6 twine check dist/*`:                   {"--with twine>=6"},
		"uvx --from mkdocs==1.6.1 \\\n  --with mkdocs-material \\\n  mkdocs build": {"--with mkdocs-material"},

		`uvx --python 3.13 --exclude-newer 2000-01-01T00:00:00Z pre-commit@0.0.4 run "$hook"`: nil,
		`uvx --from mkdocs==1.6.1 --with mkdocs-material==9.7.6 mkdocs build`:                 nil,
		`uv run pytest --with-coverage`:                                                       nil,
		`npx playwright install --with-deps chromium`:                                         nil,
		`# uvx pre-commit and --with pytest, named in a comment`:                              nil,
	} {
		if got := FreshResolves(line); !slices.Equal(got, want) {
			t.Errorf("FreshResolves(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestLoadRefusesAThirdPartyPinItCannotHoldToACommit(t *testing.T) {
	commit := strings.Repeat("c", 40)
	for name, section := range map[string]string{
		"an action by tag alone":      "actions:\n  - uses: astral-sh/setup-uv\n    version: v7.1.2\n",
		"an action on a moving major": "actions:\n  - uses: astral-sh/setup-uv\n    version: v7\n    sha: " + commit + "\n",
		"an abbreviated action sha":   "actions:\n  - uses: astral-sh/setup-uv\n    version: v7.1.2\n    sha: c0ffee1\n",
		"an uppercase action sha":     "actions:\n  - uses: astral-sh/setup-uv\n    version: v7.1.2\n    sha: " + strings.ToUpper(commit) + "\n",
		"a hook by tag alone":         "hooks:\n  - repo: https://github.com/astral-sh/ruff-pre-commit\n    rev: v0.17.1\n",
		"a hook on gitlab by tag":     "hooks:\n  - repo: https://gitlab.com/datapointchris/check-json5\n    rev: v1.0.0\n",
		"an abbreviated hook sha":     "hooks:\n  - repo: https://github.com/astral-sh/ruff-pre-commit\n    rev: v0.17.1\n    sha: c0ffee1\n",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := fstest.MapFS{File: {Data: []byte("version: 1\nhosted_runner: ubuntu-99.04\n" + section)}}
			if _, err := Load(fixture); err == nil {
				t.Error("loaded without complaint")
			}
		})
	}
}

func TestLoadAcceptsAFirstPartyTagAndAThirdPartyCommit(t *testing.T) {
	fixture := fstest.MapFS{File: {Data: []byte("version: 1\nhosted_runner: ubuntu-99.04\nactions:\n" +
		"  - uses: actions/checkout\n    version: v7\n" +
		"  - uses: datapointchris/reusable-workflows/.github/workflows/validate-stacks.yml\n    version: v1.12.0\n" +
		"  - uses: astral-sh/setup-uv\n    version: v7.1.2\n    sha: " + strings.Repeat("c", 40) + "\n" +
		"hooks:\n" +
		"  - repo: https://github.com/datapointchris/refcheck\n    rev: v2.7.4\n" +
		"  - repo: https://github.com/shellcheck-py/shellcheck-py\n    rev: v0.10.0.1\n    sha: " + strings.Repeat("d", 40) + "\n")}}
	if _, err := Load(fixture); err != nil {
		t.Errorf("Load: %v", err)
	}
}

func TestApplyDependencyVersionsPinsADeclaredModuleOnly(t *testing.T) {
	manifest := &Toolchain{Version: 1, Tools: []Tool{{Module: "mvdan.cc/gofumpt", Version: "v0.12.0"}}}
	block := "        additional_dependencies:\n" +
		"          - mvdan.cc/gofumpt@" + Pin + "\n" +
		"          - example.com/undeclared@v1.0.0\n"

	got := manifest.ApplyDependencyVersions(block)

	if !strings.Contains(got, "- mvdan.cc/gofumpt@v0.12.0\n") {
		t.Errorf("the declared module did not take its pin: %q", got)
	}
	if !strings.Contains(got, "- example.com/undeclared@v1.0.0\n") {
		t.Errorf("an undeclared module was rewritten: %q", got)
	}
}

// A third-party hook runs at the commit its tag names, with the tag beside it.
// A line forge froze earlier is read again, so a bump moves both. A
// first-party hook stays on its tag.
func TestApplyRevsFreezesAThirdPartyHookAtItsCommit(t *testing.T) {
	commit := strings.Repeat("e", 40)
	manifest := &Toolchain{Version: 9, Hooks: []Hook{
		{Repo: "https://github.com/jdx/jactionlint", Rev: "v9.9.9", Sha: commit},
		{Repo: "https://github.com/datapointchris/refcheck", Rev: "v2.7.4"},
	}}
	block := "  - repo: https://github.com/jdx/jactionlint\n    rev: " + strings.Repeat("0", 40) + "  # frozen: v1.0.0\n    hooks:\n      - id: jactionlint\n" +
		"  - repo: https://github.com/datapointchris/refcheck\n    rev: v0.2.1\n    hooks:\n      - id: refcheck\n"

	got := manifest.ApplyRevs(block)

	for _, want := range []string{"    rev: " + commit + "  # frozen: v9.9.9\n", "    rev: v2.7.4\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("ApplyRevs does not write %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "v1.0.0") || strings.Contains(got, "v0.2.1") {
		t.Errorf("a block rev survived the override:\n%s", got)
	}
}

func TestApplyToolVersionsOverridesGoInstall(t *testing.T) {
	manifest := &Toolchain{
		Version: 9,
		Tools:   []Tool{{Module: "example.com/lint/cmd/lint", Version: "v9.9.9"}},
	}

	got := manifest.ApplyToolVersions("          go install example.com/lint/cmd/lint@v1.0.0\n")

	if !strings.Contains(got, "@v9.9.9") {
		t.Errorf("manifest tool version not applied: %q", got)
	}
	if strings.Contains(got, "@v1.0.0") {
		t.Errorf("block version survived the override: %q", got)
	}
}

// A block asking for a sha256 or commit the entry does not declare keeps its
// placeholder, so Unpinned refuses the file rather than shipping no check.
func TestApplyBinaryVersionsOverridesBlockPin(t *testing.T) {
	commit := strings.Repeat("c", 40)
	arm64 := strings.Repeat("a", 64)
	manifest := &Toolchain{
		Version:  9,
		Binaries: []Binary{{Name: "bats", Version: "9.9.9", Commit: commit}, {Name: "jq", Version: "1.8.2", Sha256Arm64: arm64}},
	}

	got := manifest.ApplyBinaryVersions("          bats_version=\"0.0.1\"\n          bats_commit=\"" + Pin + "\"\n          jq_sha256=\"" + Pin + "\"\n          jq_sha256_arm64=\"" + Pin + "\"\n")

	for _, want := range []string{`bats_version="9.9.9"`, `bats_commit="` + commit + `"`, `jq_sha256="` + Pin + `"`, `jq_sha256_arm64="` + arm64 + `"`} {
		if !strings.Contains(got, want) {
			t.Errorf("want %s in %q", want, got)
		}
	}
	if strings.Contains(got, "0.0.1") {
		t.Errorf("block version survived the override: %q", got)
	}
}

// A tool whose name holds an underscore must still be pinned. When the name
// pattern excluded underscores this matched nothing and failed silently, so the
// block kept whatever version it happened to name.
func TestApplyBinaryVersionsHandlesUnderscoredName(t *testing.T) {
	manifest := &Toolchain{
		Version:  9,
		Binaries: []Binary{{Name: "bats_support", Version: "0.3.0"}},
	}

	got := manifest.ApplyBinaryVersions("          bats_support_version=\"0.0.1\"\n")

	if !strings.Contains(got, `bats_support_version="0.3.0"`) {
		t.Errorf("underscored binary name not pinned: %q", got)
	}
}

// A block may pin a version the manifest does not own; only managed names are
// rewritten, so an unrelated assignment of the same shape is left intact.
func TestApplyBinaryVersionsLeavesUnmanagedNameAlone(t *testing.T) {
	manifest := &Toolchain{Version: 9, Binaries: []Binary{{Name: "bats", Version: "9.9.9"}}}

	got := manifest.ApplyBinaryVersions("          hadolint_version=\"1.2.3\"\n")

	if !strings.Contains(got, `hadolint_version="1.2.3"`) {
		t.Errorf("unmanaged binary version was rewritten: %q", got)
	}
}

// A repo's own version file is the repo's business; only the literal
// `<name>-version:` input is the manifest's to pin.
func TestApplyRuntimeVersionsLeavesVersionFileAlone(t *testing.T) {
	manifest := &Toolchain{Version: 9, Runtimes: []Runtime{{Name: "node", Version: "24"}}}

	got := manifest.ApplyRuntimeVersions("          node-version: \"18\"\n          go-version-file: api/go.mod\n")

	if !strings.Contains(got, `node-version: "24"`) {
		t.Errorf("runtime version not applied: %q", got)
	}
	if !strings.Contains(got, "go-version-file: api/go.mod") {
		t.Errorf("version-file input was rewritten: %q", got)
	}
}

// A repo that treats ruff as a fleet tool rather than a project dependency does
// not declare it, and `uv run ruff` then failed to spawn instead of linting.
// CI uses uvx, pinned to the same rev as the pre-commit hook so the two cannot
// report different findings.
func TestApplyUvxVersionsTracksTheHookRev(t *testing.T) {
	manifest := &Toolchain{Version: 9}
	manifest.Hooks = append(manifest.Hooks, Hook{Repo: "https://github.com/astral-sh/ruff-pre-commit", Rev: "v9.9.9"})

	got := manifest.ApplyUvxVersions("      - run: uvx ruff@0.0.1 check .\n")
	if want := "      - run: uvx ruff@9.9.9 check .\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	unmapped := "      - run: uvx somethingelse@1.2.3 --help\n"
	if got := manifest.ApplyUvxVersions(unmapped); got != unmapped {
		t.Errorf("unmapped tool rewritten: %q", got)
	}
}

// The hooks job names an interpreter, a date and a version on one line, and a
// value left behind is a dependency tree that moves under CI.
func TestADatedUvxLineTakesTheDeclaredDateAndVersion(t *testing.T) {
	manifest := &Toolchain{
		Version:     1,
		Runtimes:    []Runtime{{Name: "python", Version: "3.13"}},
		PythonTools: []PythonTool{{Name: "pre-commit", Version: "4.7.0", ExcludeNewer: "2026-12-08T00:00:00Z"}},
	}
	want := `uvx --python 3.13 --exclude-newer 2026-12-08T00:00:00Z pre-commit@4.7.0 run "$hook"`

	for name, line := range map[string]string{
		"the block's pins": `uvx --python {{pin}} --exclude-newer {{pin}} pre-commit@{{pin}} run "$hook"`,
		"an older pin":     `uvx --python 3.13 --exclude-newer 2026-01-01T00:00:00Z pre-commit@4.0.0 run "$hook"`,
	} {
		if got := manifest.ApplyAll(line); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// An older commit has to move to the declared one, or a hand-written workflow
// pinned once by hand never takes a bump.
func TestADeclaredCommitReplacesWhateverRefTheLineHeld(t *testing.T) {
	commit := strings.Repeat("c", 40)
	manifest := &Toolchain{Version: 1, Actions: []Action{{Uses: "astral-sh/setup-uv", Version: "v7.1.2", Sha: commit}}}
	want := "      - uses: astral-sh/setup-uv@" + commit + " # v7.1.2"

	for name, line := range map[string]string{
		"a tag":                  "      - uses: astral-sh/setup-uv@v6",
		"the block's pin":        "      - uses: astral-sh/setup-uv@" + Pin,
		"an older commit":        "      - uses: astral-sh/setup-uv@" + strings.Repeat("0", 40) + " # v6.0.0",
		"a commit with no label": "      - uses: astral-sh/setup-uv@" + strings.Repeat("0", 40),
	} {
		if got := manifest.ApplyActionVersions(line); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}

	// The note says something about v6.0.0, so splicing it onto the new release
	// would put words in the author's mouth.
	note := "      - uses: astral-sh/setup-uv@v6.0.0 # v6.0.0 until the cache bug is fixed"
	got := manifest.ApplyActionVersions(note)
	if got != want+" # v6.0.0 until the cache bug is fixed" {
		t.Errorf("the note was not kept whole: %q", got)
	}
	if again := manifest.ApplyActionVersions(got); again != got {
		t.Errorf("a second pass changed the line again: %q", again)
	}
}

func TestTheRefusalOfATagAloneAsksForBothFields(t *testing.T) {
	fixture := fstest.MapFS{File: {Data: []byte("version: 1\nhosted_runner: ubuntu-99.04\nactions:\n  - uses: github/codeql-action/init\n    version: v3\n")}}
	_, err := Load(fixture)
	if err == nil {
		t.Fatal("loaded without complaint")
	}
	for _, want := range []string{"set version to an exact release", "sha to the commit it tags", "https://github.com/github/codeql-action '"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
}

func TestEveryDownloadingActionStepNamesThePinnedRelease(t *testing.T) {
	manifest := &Toolchain{Version: 1, Hooks: []Hook{{Repo: hookPinnedTools["uv"], Rev: "0.9.1"}}}
	workflow := strings.Join([]string{
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          version: 0.4.0",
		"      - uses: goreleaser/goreleaser-action@v6",
		"        with:",
		"          version: v2.1.0",
		"      - name: no with",
		"        uses: astral-sh/setup-uv@v7 # v7.0.0",
		"",
		"      - run: echo version: 1",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          enable-cache: true",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          version: 0.9.1",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          version: ${{ steps.uv.outputs.version }}",
	}, "\n")
	want := strings.Join([]string{
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		`          version: "0.9.1"`,
		"      - uses: goreleaser/goreleaser-action@v6",
		"        with:",
		"          version: v2.1.0",
		"      - name: no with",
		"        uses: astral-sh/setup-uv@v7 # v7.0.0",
		"        with:",
		`          version: "0.9.1"`,
		"",
		"      - run: echo version: 1",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		`          version: "0.9.1"`,
		"          enable-cache: true",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          version: 0.9.1",
		"      - uses: astral-sh/setup-uv@v7",
		"        with:",
		"          version: ${{ steps.uv.outputs.version }}",
	}, "\n")

	got := manifest.ApplyActionReleaseInputs(workflow)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if again := manifest.ApplyActionReleaseInputs(got); again != got {
		t.Errorf("a second pass changed the workflow again:\n%s", again)
	}
}

func TestAnActionPinnedToACommitKeepsItsCommit(t *testing.T) {
	manifest := &Toolchain{Version: 1, Actions: []Action{{Uses: "actions/checkout", Version: "v9"}}}
	line := "      - uses: actions/checkout@0123456789abcdef0123456789abcdef01234567 # v4.1.1\n"

	if got := manifest.ApplyActionVersions(line); got != line {
		t.Errorf("a commit pin was loosened to a tag: %q", got)
	}
}

// A hand-written release job builds against the Go it names, often a matrix of
// several, and one declared version would collapse it.
func TestAWorkflowForgeDidNotWriteKeepsItsRuntimes(t *testing.T) {
	manifest := &Toolchain{
		Version:  1,
		Actions:  []Action{{Uses: "actions/setup-go", Version: "v9"}},
		Runtimes: []Runtime{{Name: "go", Version: "1.99"}},
	}

	got := manifest.ApplyWorkflowPins("      - uses: actions/setup-go@v1\n        with:\n          go-version: \"1.21\"\n")

	if !strings.Contains(got, "actions/setup-go@v9") {
		t.Errorf("the action pin was not applied: %q", got)
	}
	if !strings.Contains(got, `go-version: "1.21"`) {
		t.Errorf("the runtime was rewritten: %q", got)
	}
}

// GitHub moves ubuntu-latest to a new release on its own schedule, so a
// workflow forge did not write is pinned the same as one it did. A matrix and
// the condition reading it move together, or the condition stops matching.
func TestAWorkflowForgeDidNotWriteRunsOnTheDeclaredImage(t *testing.T) {
	manifest := &Toolchain{Version: 1, HostedRunner: "ubuntu-99.04", MacOSRunner: "xcode-99"}
	workflow := "jobs:\n" +
		"  build:\n" +
		"    runs-on: ubuntu-latest\n" +
		"  old:\n" +
		"    runs-on: ubuntu-22.04\n" +
		"  app:\n" +
		"    runs-on: xcode-26\n" +
		"  cross:\n" +
		"    strategy:\n" +
		"      matrix:\n" +
		"        os: [ubuntu-latest, xcode-26, macos-latest, windows-latest]\n" +
		"    if: matrix.os == 'ubuntu-latest'\n"

	got := manifest.ApplyWorkflowPins(workflow)

	want := strings.NewReplacer("ubuntu-latest", "ubuntu-99.04", "ubuntu-22.04", "ubuntu-99.04", "xcode-26", "xcode-99").Replace(workflow)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Each of these names a machine the pin does not describe, or is prose about a
// runner rather than a choice of one.
func TestARunnerLabelThePinDoesNotDescribeIsLeftAlone(t *testing.T) {
	manifest := &Toolchain{Version: 1, HostedRunner: "ubuntu-99.04"}
	for _, line := range []string{
		"    runs-on: ubuntu-24.04-arm\n",
		"    runs-on: ubuntu-latest-4-cores\n",
		"    runs-on: ubuntu-slim\n",
		"    runs-on: [self-hosted, private-ci]\n",
		"    runs-on: macos-latest\n",
		"    # ubuntu-latest moves to a new release on GitHub's schedule\n",
		"    container: my-ubuntu-latest\n",
	} {
		if got := manifest.ApplyRunnerLabels(line); got != line {
			t.Errorf("rewritten: %q became %q", line, got)
		}
	}
}

// writeDeclaration writes a declaration holding a stamp and the sections the
// fragment adds, each written with a leading comma.
func writeDeclaration(t *testing.T, fragment string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pinned-versions.json")
	if err := os.WriteFile(path, []byte(`{"stamp": {"version": 1}`+fragment+`}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const hostedImage = `, "runners": {"hosted": "ubuntu-26.04"}`

// Every command loads the declaration through LoadFile, so a second copy of a
// version CI already takes from a hook pin is refused there.
func TestLoadFileRefusesABinariesEntryForAHookPinnedTool(t *testing.T) {
	_, err := LoadFile(writeDeclaration(t, hostedImage+`, "binaries": {"pins": [{"name": "ruff", "version": "0.12.5"}]}`))
	if err == nil || !strings.Contains(err.Error(), "ruff") {
		t.Errorf("LoadFile = %v, want a refusal naming ruff", err)
	}
}

func TestLoadFileReadsTheHostedImage(t *testing.T) {
	manifest, err := LoadFile(writeDeclaration(t, `, "runners": {"reason": "why", "hosted": "ubuntu-26.04", "macos": "xcode-27"}`))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if manifest.HostedRunner != "ubuntu-26.04" || manifest.MacOSRunner != "xcode-27" {
		t.Errorf("HostedRunner, MacOSRunner = %q, %q, want ubuntu-26.04, xcode-27", manifest.HostedRunner, manifest.MacOSRunner)
	}
	if _, err := LoadFile(writeDeclaration(t, `, "runners": {"hosted": "ubuntu-26.04", "macos": "macos-latest"}`)); err == nil || !strings.Contains(err.Error(), "runners.macos") {
		t.Errorf("LoadFile = %v, want a refusal naming runners.macos", err)
	}
}

// The vocabulary sits beside the declaration, which names it by a path relative
// to itself. A named file that cannot be read refuses the declaration, because
// every private repo's lint config would otherwise lose the labels in silence.
func TestLoadFileReadsTheRunnerLabelsTheDeclarationNames(t *testing.T) {
	path := writeDeclaration(t, `, "runners": {"hosted": "ubuntu-26.04", "self_hosted_labels": "ci-runner-labels.yaml"}`)
	vocabulary := "schema_version: 1\nlabels:\n  - name: self-hosted\n    promises: a fleet machine\n  - name: daemon-free\n    carried_by_sets: {pod: [plain]}\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "ci-runner-labels.yaml"), []byte(vocabulary), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if want := []string{"self-hosted", "daemon-free"}; !slices.Equal(manifest.SelfHostedLabels, want) {
		t.Errorf("SelfHostedLabels = %v, want %v", manifest.SelfHostedLabels, want)
	}

	missing := writeDeclaration(t, `, "runners": {"hosted": "ubuntu-26.04", "self_hosted_labels": "ci-runner-labels.yaml"}`)
	if _, err := LoadFile(missing); err == nil || !strings.Contains(err.Error(), "runners.self_hosted_labels") {
		t.Errorf("LoadFile = %v, want a refusal naming runners.self_hosted_labels", err)
	}
}

// No image would write a bare runs-on into every workflow, and a floating
// label is the thing the pin replaces.
func TestLoadFileRefusesAHostedImageThatIsNotOneRelease(t *testing.T) {
	for name, runners := range map[string]string{
		"absent":    "",
		"empty":     `, "runners": {"hosted": ""}`,
		"floating":  `, "runners": {"hosted": "ubuntu-latest"}`,
		"a variant": `, "runners": {"hosted": "ubuntu-24.04-arm"}`,
	} {
		if _, err := LoadFile(writeDeclaration(t, runners)); err == nil || !strings.Contains(err.Error(), "runners.hosted") {
			t.Errorf("%s: LoadFile = %v, want a refusal naming runners.hosted", name, err)
		}
	}
}
