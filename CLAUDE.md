# forge

## What is Forge

Forge **acts on repos**: it runs an operation against each repo in a selection. Command
execution, reusable maintenance scripts ("dies"), and the composable pre-commit and CI
standardization systems.

**The split with fleet is granularity, not read versus write.** Every operation here is "do this to
a repo"; the sweep machinery — selection, `-F`, running across the portfolio — is how one operation
reaches many repos, not a different kind of operation. `fleet`'s unit is the fleet as a whole, and
it does no repo-specific work beyond reading each repo to assemble a view of it.

So the test for a new command is **what it operates on**. A read that runs per repo still belongs
here; a question about the fleet belongs in fleet even if answering it one day means writing
something.

## Architecture

`forge --help` lists the Cobra commands in `cmd/`. What is not guessable from it:

- **`repos apply <die>` runs unprompted; bare `repos apply` asks.** Naming a die is its own
  confirmation. The unaliased form prints the plan, takes `--yes`, and refuses off a TTY rather than
  blocking on a closed stdin. Neither form reaches a `ByHand` finding: `reconcile.Apply` skips
  anything not `Actionable()`.
- **`directories` targets live in forge's own config, never the registry.** The registry is read by
  other tools, and each takes an entry there to be a git repo with a GitHub remote. Both nouns come
  from one `reconcileNoun` factory, and `TestBothNounsSpellTheSharedVerbsIdentically` keeps them level.
- **`-c` is declared on each command that opens the registry and on `config`, never on the root.** A
  root persistent flag is advertised on every subcommand, including ones that never open the registry.
  `loadRepos` refuses a command that has not declared it, and `cmd/flagscope_test.go` pins the set.
- **`cli` reads installed CLIs from the outside only** — `--help`, plus cobra's `__complete` where a
  tool has one. It never runs a bare subcommand, because a noun that performs a read with no verb
  would fire that read against a live API. It reports variation and exits 0 whatever it finds.
- **`lint` runs the hooks CI runs, over every file, in a throwaway clone of HEAD.** The list is
  `ci.HooksToRun` of the committed config, the one CI's hooks job starts from. That job then drops
  each hook that a stack job runs in full, so in a Go repo `lint` also runs go-test-repo-mod. CI runs
  the hooks over what a push changed, and `lint` runs them over every file, so `lint` can fail where CI
  passes. Several hooks rewrite what they check, so each repo is cloned with `--shared` under the
  cache. That borrows the repo's objects and writes nothing into its `.git`, where a worktree would
  register itself and outlive a killed run.
- **The clone gets each package's `node_modules` as a mirror, never a link to the directory.** The
  vue hooks resolve their tools there. Top-level dot-directories other than `.bin` are left out,
  because vue-tsc, jiti and Vue's global types write caches there, and a whole-directory link would
  send those writes into the checkout. A link npm made is recreated rather than followed: a
  workspace package such as `node_modules/shared -> ../shared` points at the clone's copy, which is
  HEAD's, and `.bin` and `@scope` entries are rebuilt the same way. A package's `postinstall` then
  runs in the clone, as `npm ci` runs it in CI. Nuxt's generates the types its typecheck reads.
- **`lint` starts pre-commit once per repo and reads each hook's result from the verbose output.** The
  run takes a copy of the config with `fail_fast` off, so a failure hides no later hook, and `SKIP`
  names the hooks left out. A hook runs alone only where the shared run printed no result for it, as
  when another hook's environment cannot be set up. A hook that still has none is never `passed`.
- **A `lint` run stops whole.** pre-commit and npm lead their own process groups, and a timeout or
  Ctrl-C kills the group, so no tool outlives the clone it runs in. The run catches the signal
  itself for that reason, and removes each clone before it exits. A hook whose tool is missing
  reports `unknown`, from the shell's 127 or pre-commit's "Executable not found", and so does
  pre-commit's own exit 3, which is a hook environment it could not set up. None moves the exit
  code.
- **forge chooses no pin; it writes a pin that a person chose.** `toolchain show` reads the file
  `versions_file` names and prints the path beside the version. `pins plan` and `pins apply` take
  the version as an argument and write it where one repo keeps it. A pin is chosen, not discovered.
- **`pins` runs every bump in a `headclone` of HEAD, the clone `lint` takes too.** `plan` returns
  the clone's diff, and `apply` hands that diff to `git apply`, so plan is a prefix of apply and the
  checkout gets every file or none. Both verbs read the checkout first. Where the checkout already
  holds the diff, the bump has nothing to change. Where a file in the diff has uncommitted edits,
  the bump is refused. Where nothing in the repo holds the pin, the outcome is `absent` rather than
  a refusal. When an earlier bump on the branch took a package out, the caller then reads that
  package as gone rather than as one that stays. A bump never moves a copy or a tag down. Where a lock holds several copies,
  or several sites name one image, only those on the version's release line move, because npm nests
  a copy per major and two postgres majors are two pins. `npm update` takes no version and lands on
  the newest release in range. Its result stands only where it lands on the version. Otherwise an
  override writes the version, and `npm update` runs again to apply it, because `npm install`
  never looks inside a workspace for a copy to re-resolve. In a workspace root, a package a
  workspace declares is that workspace's direct dependency. npm 11.15 to 11.17 hand a root
  override into a workspace only for a package that workspace declares, so there the bump
  refuses and names the npm release. The gomod die sets two kinds of line, so `pins` refuses to write
  either. One is a golang FROM line that `dies.GoModPinnedFromLines` names. The other is go.mod's
  `go` or `toolchain` line, read through `dies.GoModDirectives`.
- **An image bump finds its sites through `ImageSites`, and `Bumps` answers from the same sites.**
  fleet's security scans call both to decide which image findings carry a pin, so the two repos
  share one matcher. `ImageSites` starts no process, so each caller lists `ImageFiles` itself.
- **`LockKind` names the kind whose bump writes a lock, from the lock stacks the bumps read.**
  fleet's security scans pin a package advisory only in a lock that it names. A lock that no bump
  writes, such as `poetry.lock`, gets no pin, so its finding goes to a fix rather than a bump.

**Embedded assets.** Blocks, configs, scripts and CI blocks are embedded via `//go:embed` in
`embed.go`, and there is no filesystem mode. The one extraction is the `pyproject` die, which
materializes `merge_pyproject_tools.py`, its lock and its template: tomlkit is the only
lossless TOML editor in either ecosystem, and a round-trip that drops a repo's comments is a
replacement rather than a merge. They go to `$XDG_CACHE_HOME/forge/pyproject-merge/<hash>`, named by
what they hold. uv keeps one environment for each script path, so a temp directory would leave one
behind on every run. The script's tests are `pre-commit/scripts/run_tests.sh`, run as a hook on
`^pre-commit/`.

**tomlkit is the merge script's own dependency, so forge locks it rather than the versions file.**
The script's header names it, and `merge_pyproject_tools.py.lock` holds its release and hashes. The
die and `run_tests.sh` both run from that lock, and uv refuses a download whose hash differs. After
a change to the header, `uv lock --script pre-commit/scripts/merge_pyproject_tools.py` rewrites the
lock, and `--upgrade` moves the release.

**The registry** (wherever `repos_registry` points) gives each repo `name`, `path`, `status`
(`active`/`dormant`/`retired`) and a required `owner`. A reference clone is an entry whose owner
differs from the registry's own, derived by `LoadSyncerConfig` into `Repo.Reference`. Reading a
*present* owner as the marker once made every implicit sweep select nothing.

**Machine config** (`$XDG_CONFIG_HOME/forge/config.yml`) holds `maintained_directories` in YAML, so
each entry keeps its reason beside it. Unknown keys are an error, because a misspelled key leaves a
directory undeclared and an undeclared directory reads as converged. `Repo` and `Toolchain` carry
both `json` and `yaml` tags because yaml.v3 lowercases field names, so `sql_dialect` would arrive as
nil. `TestRepoParsesIdenticallyFromJSONAndYAML` pins it.

**`toolchain` on a registry entry is declared, never detected.** It names `components` (a `stack` and
its `dir`) and `sql_dialect`. The portfolio has five layouts for where a Go service lives, and no
layout reveals a SQL dialect. Every target resolves by name through `runner.SelectRepos`, never from
the working directory.

**`directory` runs a maintained directory's hooks through a throwaway git index**: a bare repo in
`$XDG_CACHE_HOME/forge/directories/<name>.git` with the directory as its work tree, because a `.git`
in a Syncthing folder conflicts on every peer. `GIT_DIR`/`GIT_WORK_TREE` go in the environment,
because pre-commit re-invokes git. `git init` refuses while `GIT_WORK_TREE` is set, so creation
drops it. Hook environments install first in a clean throwaway repo, because a build backend runs its
own git — check-json5 builds with poetry — and trips on the inherited variables.

**Repo selection** — every command resolves its repos through `runner.SelectRepos(repos, names)`. With no `-F` it returns `status: active` only, and **excludes reference clones**: no implicit operation should ever write to a repo we don't own. Naming repos explicitly with `-F` overrides both, so a clone or a dormant repo stays reachable on purpose. Retired repos are the one status `-F` cannot reach. A name that matches nothing is a usage error, exit 2, on every command that takes names, because a run that dropped it would report the rest and a caller would read the dropped name as passing.

**`--checkout <path>` moves one registry entry to a git worktree for one run.** The registry names
each repo's primary checkout. Other sessions share that checkout, and the commit hook guards it.
When a session works in a worktree, it passes `--checkout .`. `config.CheckoutOf` asks git for the
path's main worktree and names the entry whose path that is. `pointAtCheckouts` matches every path
before it moves any entry, and returns each checkout's repo for the caller to select beside its own
names. When a run is given only `--checkout`, it reaches that one repo, not every active repo at
its primary checkout. It is a flag rather than a reading of the working directory, so the subject
is named at the call site. `repos`, `test`, `lint` and `pins` declare it. `directories` does not,
because a maintained directory is not a git repo.

**Selection is not the only gate, and the second one decides what a die may do.** Reaching a repo is `SelectRepos`; acting on it is each die's own applicability test, and for `precommit` that test is `maintained` in `dies/precommit.go`. A declaration answers for a repo somebody works in, and forge's own `# forge-toolchain:` stamp answers for one nobody does. The doc comments on `maintained` and the `byStamp` constant say why the stamp is enough, and what a stamped repo with no declaration generates. **The stamp authorizes correcting what forge wrote and nothing else**: first deployment still needs a declaration, and git hooks forge never installed are not installed by it. Those hooks are still *measured* there and reported `ByHand`, because a stage the config names with no hook installed is broken whether or not forge may fix it.

**The stamp that authorizes those four files lives in only one of them**, so deleting `.pre-commit-config.yaml` returns the other three to exactly that unreachable state. `strandedToolConfigs` is what closes it: with no declaration and no config at all, the three generic tool configs are reported `ByHand` when **all three** are present. Forge deploys them together, so the full set is evidence forge wrote there and a lone `.editorconfig` is not. That evidence is weaker than a stamp and can afford to be, because what it authorizes is a report — nothing is written, overwritten or removed, and a stamp is still what would be needed to touch them.

**Dormant is excluded from implicit sweeps, and that is most of the portfolio** (`jq -r '.repos[].status' "$(repos-registry)" | sort | uniq -c`). `runner.ActiveRepos` says why a sweep leaves it out. **Status is required, and forge supplies no meaning for an absent one.** The registry's own suite refuses an entry without it at commit time, so `ActiveRepos` matches `active` plainly and an entry with no status is swept by nothing. `cliaudit.Discover` selects through `SelectRepos` with no names, so it reads the same set. The loader does not refuse one, because it also reads `exemplar-repos.json`, whose entries have no lifecycle and declare none.

**Data flow for a reconcile verb:** load the registry → `SelectRepos` (retired, dormant and reference clones dropped unless named) → build one `Assets` (embedded trees + manifest) shared by the walk → `AssessAll` (Observe then Diff per repo per die, refusals isolated) → fold each repo through the verb's lens and render its rows → for `apply`, perform and render outcomes → record the run → exit 0/1/3.

**`AssessAll` measures one repo per CPU at once, and rows print in registry order as they land.** The
dies spend most of a walk waiting on `gh`, pre-commit and uv, so a serial walk leaves the machine
idle. A repo's own dies still run in turn. A repo's rows print once it and every repo above it are
measured. Where stderr is a terminal, a status line under the rows counts the measured repos and
names the ones still running. `apply` performs serially, after the whole plan has printed.

**`repos exec` runs one repo per CPU at once too.** The first repo still running writes straight
through, and `runner.heldOutput` keeps each later repo's lines in memory until its turn. So the output
is in registry order, and a long command in one repo still prints as it goes.

`repos exec` requires a `.git/` and skips anything without one. The reconcile verbs do not:
`Target.Versioned()` reads the filesystem, and the dies needing a remote report themselves not-applicable.
A target whose path does not exist is a repo not cloned on this machine. `reconcile.Assess` refuses
it before any die observes it. Measured anyway, every file would read as missing, and `apply` would
create the directory and write into it. So each verb exits 3 there and writes nothing.

## Dies

A die is a Go value implementing `reconcile.Die`: `Observe` reads, `Diff` is pure, `Perform` is the only writer. `plan` is a **prefix of apply's call graph** rather than apply with a flag off, so no die contains a branch asking whether it may write — there is no branch that can be wrong. `forge dies list` enumerates them; `dies/builtin.go` is the registry, and a die carries its own description and tags rather than having them in a side-file that can disagree.

**One die reads another's output, so apply performs in registry order.** The ci die takes the hooks
job's steps from the `.pre-commit-config.yaml` that the precommit die writes. The walk measures every
die before any die performs. So ci's first measurement reads the config from before the apply. ci
implements `reconcile.ReadsOutput`, naming precommit. Where precommit wrote to a repo, apply measures
ci there again and acts on that measurement. It prints ci's row again when that row differs from the
plan. `plan` and `check` still show ci against the config on disk.
`TestEveryDieSitsAfterTheDiesItReads` holds each reader after the dies it names in `Builtin()`.

**`Change` is the contract.** `Verdict` is matched/missing/stale/undeclared/**unknown**; `Repair` is automatic/by_hand/none.

- **`plan` keeps `Automatic` repairs** — the repo differs from the standard, which is what apply is for.
- **`check` keeps `ByHand` findings** — a hand-written pipeline, an unmarked custom hook, a missing CLAUDE.md. Real drift apply cannot fix.
- **`Unknown` is neither**, and never moves the exit code. `gh` unauthenticated is not fifty drifted repos, and apply is not the fix for a login. *Unverified is not permission.*
- **`Undeclared` is never actionable.** Forge does not delete what it did not put there.
- **`Detail` is the whole line a person reads.** It names the item, then what was found and what was expected, in the shape `<item> has <found>; expected <wanted>` or `missing <kind>: <item>`. It never says why the standard holds, and never how to fix it. A fix apply cannot make goes in `Advice`, set only where an exact one exists, and prints beneath the finding as `fix: <advice>`. `--json` carries the found value as `observed` where a die sets one, the fix as `advice`, and no structured expected value. A row with one change prints that line as its own text. A row with several prints a count, with each line beneath it. An `Unknown` item's Detail is its cause, printed on the row beside the count of what could not be measured.

**Exit codes**, following terraform's `-detailed-exitcode`: 0 converged, 1 pending changes, 2 usage, 3 something is wrong. `plan` answers 0/1 and 3 only on a refusal; `check` answers 0/3 and never 1.

**The property test is the point.** `dies/property_test.go` runs `Observe` + `Diff` for every registered die against a fixture sandbox and fails if anything changed. A new die is safe by default rather than safe by declaration.

**Every process a die starts goes through `runProcess` in `dies/command.go`.** The dies reach git,
`gh`, uv, pre-commit and jactionlint, and a timeout or an environment change for those belongs in one
place. Callers use one of its three shapes. `runIn` returns stdout and puts stderr in the error,
because `gh` prints API errors to stdout. Where stderr is empty, the error carries stdout, because
pre-commit writes its reason there. `pipeTo` sends a request body on stdin. `runValidator` reads
stdout and stderr as one stream and returns the whole complaint, or an error where the tool gave no
verdict. Its caller picks the line a person reads. jactionlint's is the first, and pre-commit's is
the key and the reason at the end, which `preCommitReason` joins. Outside `dies`, these
files start processes of their own, each for its package's purpose:

- `config/checkout.go`: `gitIn`, for the two reads that match a `--checkout` path to its entry
- `pins/pins.go`: `gitApply` and `workspace.output`, for a bump's clone
- `runner/runner.go`: `ExecuteInRepo`, for `repos exec`
- `directory/index.go`: the throwaway index's git calls, hook setup and `Run`
- `lint/lint.go`: `bounded`, which puts each hook in its own process group
- `headclone/headclone.go`: `Git`, for the clone `lint` and `pins` take
- `suites/suites.go`: `execute`, for `forge test`

## Pre-commit Standardization System

`precommit/generate.go` composes `.pre-commit-config.yaml` from the numbered fragments in
`pre-commit/blocks/`, as pure functions over text, so the `precommit` die's `Observe` cannot write.
Which stack blocks apply, and **where each runs**, come from the repo's declared
`toolchain.components`, never a filesystem probe. Three of the categories listed below do follow
what the die reads in the repo: `git`, `python-scripts` and `go-release`. Stack blocks carry `{{dir}}` and `{{dirprefix}}`. Identical renders
collapse; differing ones get their hook ids suffixed with the directory. A block must appear in
`categoryMap` or `genericBlocks`, and one in neither is an error rather than a silent default.

These categories are seeded by `Generate` rather than by a component:

- `sql` follows a declared `sql_dialect`, because nothing in a `.sql` file says which dialect it is.
- `compose-projects` follows a declared `compose_projects` entry. Each project names its compose
  files and an env file. The hook merges the files in order, interpolates them from the env file,
  and runs `docker compose config` on the result. That catches an unset variable or a refused
  override. A project needs an env file, because without one the docker block's per-file parse
  already checks its files. It needs a docker component, because CI installs docker compose only
  where one is declared.
- `openapi` follows a declared `openapi_specs` entry, because no layout says which JSON file is
  a contract that readers import. Its one hook runs `tools/openapi-breaking`, which the precommit
  die writes whole and 0755 from `pre-commit/scripts/`, as `precommit.HookScripts` lists it. A
  local hook runs on any clone, and a path outside the repo is on none, so the script is committed
  beside the config. Its usage says how it picks the base, the order the swift standard's oasdiff
  rule binds. It passes `--fail-on ERR` and the severity levels itself, and a flag outranks the
  repo's own `.oasdiff.yaml`. That file is where a repo names the breaks a release makes on
  purpose, under `err-ignore`. oasdiff installs into the hook's environment from the `tools` pin.
  The hook takes `always_run` rather than `files`. A run that names no base compares with a
  release tag, and the files in the run's scope say nothing about that. So the script skips a
  document that matches its base copy itself. The script is no tool config, so a change to it
  does not widen CI's hooks job to every file. An entry's `compare_pushes_with_release` compares
  a push with the newest release too, for a repo whose push releases the document.
- `git` (conventional-commits and ci-skip-marker) follows whether the target is versioned. On an
  unversioned target each would be a hook that can never fire, and `uninstalledHooks` would not
  report it. ci-skip-marker refuses a message holding a CI skip marker in GitHub's or Bitbucket's
  documented spellings. It goes to every versioned repo rather than to the `actions` category,
  because that category follows a declared component rather than whether a repo runs CI, so a
  repo with workflows and no such component would go without it.
- `python-scripts` follows a scan of tracked files for extensionless apps with a
  `#!/usr/bin/env -S uv run --script` shebang. identify tags those `uv`, not `python`, so the ordinary
  ruff and mypy hooks skip them without a word — and mypy's `mypy .` collects by extension, so fixing
  the tag alone would not reach them. The block re-runs all three by path, with
  `--scripts-are-modules` so two apps in one commit do not collide as `__main__`. It is omitted when
  the scan finds nothing, since a hook matching no files reports passing. The scan is detection,
  deliberately: a new app landing undeclared is the gap it closes, and a registry key cannot. The
  block is also omitted where no Python component is declared, because its hooks take their settings
  from the project: ruff would run at its defaults with no pyproject, and mypy-scripts passes
  unchecked where mypy is no dependency. The die reports those scripts `ByHand` instead, naming the
  registry edit, so a repo of uv scripts declares Python like any other Python repo.
- `go-release` (the major-marker hook) follows a declared Go component in a versioned repo whose
  workflow `uses:` go-semantic-release, read by `ci.InvokesGoSemanticRelease`. That analyzer majors
  on the marker unanchored, and a major on a Go module strands every install. A Go repo tagging
  with svu `--v0` or releasing through python-semantic-release gets no hook, since the marker cuts
  nothing there and the hook's remedy is wrong. An unreadable workflow answers yes: a spurious hook
  refuses a commit, a missing one ships the major.
**A block names only the identify tags that the oldest locked identify knows.** pre-commit refuses
a config naming an unknown tag. That refusal stops every hook in the repo. A uv repo runs
pre-commit, and so identify, from its own lock, and several lock releases from months back.
`uvx --from identify==<release> python -I -c "from identify import identify; print(sorted(identify.ALL_TAGS))"`
prints one release's tags. Only identify 2.6.18 and later knows `pyproject`, for one, so a block
selects `pyproject.toml` by its `toml` tag.

**The fleet overlay holds each check of the fleet's own deployment, never a block.** A block's
hook lands in every repo's committed config, universal-tier repos among them, which must not name
the fleet. So the fleet overlay's global `youtube-door` git hook checks that every request to
YouTube goes through ypl.

**The shell block's bats hook is guarded both ways.** A repo with no `tests/*.bats` passes; a repo
that has them and lacks bats fails at 127. A green `language: system` hook once hid seven shellcheck
findings by reporting success there. In CI, the hooks job installs bats, its helper libraries and
the declared jq, yq and rg wherever `tests/*.bats` exists, and a repo without one downloads none of
them. Each download is checked against the `sha256` its `binaries` entry records, and each clone
against its `commit`, because a version names a release and not its bytes. A block line
`<name>_sha256="{{pin}}"` or `<name>_commit="{{pin}}"` is filled like a `_version` line, and an entry
without that field leaves the placeholder for `Unpinned` to refuse. The hook runs `bats --jobs` at
the online core count where GNU parallel is on PATH, and serially where it is not.

**Every release download in a block picks its asset by `RUNNER_ARCH` and reads the runner's mirror
first.** github.com's release downloads answered 504 for hours on three days in 2026, and every
release that ran then failed. A self-hosted runner names the homelab's release-download cache in
`DOWNLOAD_MIRROR`. So each step's `download_release_asset` fetches
`$DOWNLOAD_MIRROR/${url#https://}` where that is set, and `$url` where it is unset or the mirror
fails. A hosted runner sets none, so it reads github.com as before. The step maps `X64` and `ARM64`
to the asset's own spelling of the architecture, and refuses any other. It checks `<name>_sha256`
on X64 and `<name>_sha256_arm64` on ARM64, each filled from the `binaries` entry's `sha256` and
`sha256_arm64`. reusable-workflows' `fixtures.yml` runs each such step on both architectures, with
github.com's release URLs refused.

**Blocks name no version.** Each writes `{{pin}}` where one belongs, generation fills it from the
declaration, and a pin the declaration cannot fill is a refusal rather than a placeholder shipped to
a repo (`toolchain.Unpinned`, `TestBlocksNameNoVersion`). Generation stamps the declaration's
`version` as `# forge-toolchain: N`; bump it on any pin change, because the stamp is what staged
rollout reads. `toolchain.StampPrefix` is its one definition. `forge stamp spec --json` prints it
with `dies.StampedFiles`, which a reader takes at run time instead of keeping a copy, and
`TestStampedFilesAreExactlyTheFilesTheDiesStamp` holds that list to what the dies write. A tool
forge runs outside its hook takes the release that hook pins, as `hookPinnedTools` maps them: a uvx
line in a workflow, a Python repo's dev pin, the uv that writes a lock. A `binaries` entry for one is
refused as a second copy. pre-commit itself has no hook, so it is a `python_tools` entry. Its
`exclude_newer` date fixes the dependencies that uvx resolves, because its version fixes only itself.
A bare `uvx <tool>` or `--with <package>` holds no placeholder for `Unpinned` to find. So
`toolchain.FreshResolves` names each one, and both generators refuse the file. That covers a custom
section, and a hand-written workflow is not read.
`toolchain/testdata/toolchain.yml` is the test fixture, read by no command. Its values cannot pass
for real pins: each names its tool. Load holds a third-party action or hook to an exact release
beside a full commit. Each third-party hook's rev carries its tool's name as a prerelease suffix.
Each third-party action holds a bare placeholder of both.

**Third-party hook repos run at the commit their tag names, and first-party ones at the tag.** Any
hook pin outside `github.com/datapointchris/` declares `sha` beside an exact `rev`. `ApplyRevs`
writes it as `rev: <sha>  # frozen: <rev>`, the spelling `pre-commit autoupdate --freeze` writes.
`revLineRE` reads a rev line with its comment, so a moved pin rewrites a frozen line. Load refuses
a third-party hook pin without a full commit, as it refuses an action's. `RevFor` still answers the
tag. `HookPinnedVersion` strips that tag to the release that a uvx line or a dev pin takes.

**A node hook runs on an LTS Node.** pre-commit ignores a `node` under the home directory, as fnm
installs it. There it builds the hook's environment with nodeenv's newest Node. nodejs.org lists
prereleases first, and nodeenv 1.10 fails to parse one. So the markdown and lua blocks set
`language_version: lts`. nodeenv resolves `lts` to the newest release marked LTS.

**When a block pins a Go tool under `tools`, its hook never runs the copy on `PATH`.** That copy
passes or fails by what the machine last installed, and gofumpt writes, so two releases rewrite each
other. gitleaks, gofumpt, golangci-lint, tflint, terraform-docs and kubernetes-manifests each run as
a `repo: local`, `language: golang` hook. pre-commit installs each tool
from an `additional_dependencies` item `- <module>@{{pin}}`, which `ApplyDependencyVersions` fills
from the `tools` pin. pre-commit builds it with the Go on `PATH`, or downloads a Go where there is
none, so CI runs the same hook with no install step of its own. shfmt is written in Go too, but it
runs from its own hook repo, `scop/pre-commit-shfmt`, pinned under `hooks`. That repo's `shfmt` id
runs the prebuilt release binary, so the hook needs no Go. Each hook that formats or lints Go code
runs over a whole module, never only the staged files. A formatter fed the staged files leaves the rest of the
module as it was, and the next commit touching one of those files fails on a change it did not make.
So the Go pair `cd`s into each declared directory, and golangci-lint must start beside the go.mod it
loads anyway. The tekwizely hooks walk every go.mod themselves and stay one copy.

**go-test-repo-mod tests only the packages that the staged files reach.** On 2026-12-30, fleet's
commits ran `go test -short ./...` over every package at a p90 of 433 s, over 277 commits, and many
outlasted a headless worker's 600 s tool limit. The hook runs `tools/go-test-affected-packages`,
which the precommit die writes into each repo declaring a Go component, as `HookScripts` lists it.
pre-commit passes the staged files after the `--` in the hook's args. It names no deleted file, so
the script adds the index's staged deletions. One `go list -e -test` per module gives each
package's directory, its embedded files, and each test binary's dependencies. A package is tested
where its test binary links a package holding a staged non-test `.go` file, or a cgo or assembly
source. It is also tested where it holds a staged `_test.go` file, or a staged file under its
`testdata`. Any other file tests nothing, a doc beside a package's code included. fleet's root
package links 511 of its 533 packages into its test binary, per the docs page on large Go
packages' compile memory, and a commit touching only fleet's CLAUDE.md skipped the hook before.

The module is tested whole, as the hook did before, on a staged go.mod, go.sum or go.work, an
embedded file, a testdata file outside every package, or a `.go` file in no package. A deleted
non-Go file below a package that embeds files does the same, because one of its patterns may have
matched it. So does a `go list` that cannot load a package, an index git cannot read, or a call
with no `--`. The script's usage lists each case. A test that reads a file by path outside its
`testdata` is not reached, and CI's go job still runs it in `go test ./...`.

The hook sets `files: ""`, because an embedded file can be of any type, where tekwizely's manifest
selects only `.go` and `go.mod`. It sets `require_serial`, because pre-commit otherwise splits the
files across parallel runs, and each would list the module again. `forge lint` passes every file,
go.mod among them, so it tests the whole module.
`TestTheGoTestHookTestsThePackagesTheStagedFilesReach` runs the script on a scratch module.

**go-test-repo-mod runs `go test` without each variable that a repo lists in
`.go-test-unset-variables`.** Go keys a cached test result on the go command's value of every
variable a test reads. So a run id or a session id that the environment sets anew makes every
package that reads it run again, though nothing in it changed. The script already drops what every
repo meets: git's exec path from the head of `PATH`, the caller's trace context, and the author
and committer dates. git exports the date of the commit it is making to every hook. Other such
variables belong to the environment a repo is worked in, so the repo names them in that file at
its root, one per line, each with a comment after the name. The script takes each line's leading
name and unsets it, and a repo without the file runs as before. The script names only the file, so
a universal tool's hook names nothing of the fleet's. `TestNoBlockNamesAFleetVariable` refuses a
block that names a `FLEET_` variable.
`TestTheGoTestHookRunsWithoutTheListedVariablesAndKeepsItsResult` runs the hook twice on a scratch
module and requires `(cached)`. *Rejected:* a registry key rendered into the entry. Each change to the list would then take a registry edit and a regeneration, away from the
repo's own tests of what its code reads.

**gitleaks runs beside detect-private-key in every repo, over the files that pre-commit passes.**
It reads each file as it stands, never the git index or history. So CI's hooks job scans what a
push changed, and a whole tree where the push widens its scope. `gitleaks dir` takes one path. Given
several, it scans the whole working directory and says nothing. So the hook calls it once per file.
Given a file, gitleaks also ignores the repo's `.gitleaks.toml`. So the hook passes `--config`
where that file exists. A change to `.gitleaks.toml` or `.gitleaksignore` widens CI's hooks job to
every file, as any hook config does. `--redact` keeps a found secret out of the log.

**stylua runs StyLua's release binary, installed from npm, never StyLua's own hook.** That hook is
`language: rust`, and pre-commit's cargo build takes the crate's default features, which leave out
the Lua 5.2 and LuaJIT syntaxes. Its `--syntax` accepts `All` and `Lua51` only, so a `goto` label,
which Neovim's LuaJIT runs, fails to parse. `stylua-github` installs the release binary, but finds
it through GitHub's API unauthenticated, and a spent hourly budget blocks every commit. So the lua
block is a `repo: local`, `language: node` hook installing `"@johnnymorganz/stylua-bin@{{pin}}"`,
whose per-platform packages carry the release binary from the npm registry. The StyLua repo's rev in
`hooks` stays the one declaration of the release: `hookPinnedTools` maps the package to that repo,
and `ApplyDependencyVersions` fills the quoted item with its rev.

**The mkdocs block runs the project's own mkdocs as `python -m mkdocs`, never a bare `uv run
mkdocs`.** Where the project declares no mkdocs, uv falls back to one on `PATH`. A workstation's
then passes the commit, and a runner has none. The hook takes the mypy hook's uv flags, so a repo
may keep mkdocs in a docs group that a plain `uv run` leaves out. `--directory {{dir}}` builds from
the component's `mkdocs.yml` and finds the project from there. Its `files` selects only the
component's `docs/` and `mkdocs.yml`. So a page that `docs/` reaches through a symlink into another
directory changes no file the hook selects. The stack has no CI block. The hooks job installs uv
for every repo and runs the hook by id.

**Every template in `pre-commit/configs/` that forge deploys whole carries `# forge-managed` on its
first line.** `handWritten` reads it, and a file at a managed path without it is reported rather
than overwritten (`TestEveryDeployedToolConfigCarriesTheManagedMarker`). The exception is a file
whose settings, its lines other than comments and blanks, match the template. `unattributable`
reads that file as forge's own output from before the marker, so forge adopts it and writes the
template over it, comments and marker included. `pyproject-tools.toml` is merged into a repo's
`pyproject.toml` rather than deployed, so it carries none. What each deployed config has learned:

- **markdownlint and prettier are YAML, not JSON**, because JSON cannot carry the marker and prettier
  warns on an unknown key every run. Both tools prefer the JSON file when both exist, so
  `ToolConfig.Supersedes` removes the old spelling when its content matches and reports it otherwise.
- **`.shellcheckrc` disables only SC1091/SC1090.** Never add another `disable=` line: the config this
  replaced turned off SC2155 fleetwide and hid real findings. A repo needing an exception declares
  `toolchain.shellcheck_disable` in the registry.
- **`.editorconfig` puts shell keys under `[*]`, not `[*.sh]`**, because shell executables often have
  no extension and shfmt formats an unmatched file at its tab default. **Never put a parser or printer
  flag on the shfmt hook**: one flag replaces the EditorConfig file wholesale.
- **`pyproject-tools.toml` keeps `[tool.pyright]`** although the hook enforces mypy, because
  basedpyright runs in every editor and is what drifts. Its ruff `select` is the rules every repo
  already runs, since a template nothing conforms to cannot measure drift. A rule joins it after
  the sweep that makes the fleet pass it, as `ICN` did with its import aliases (`dt`, `sa`, `sf`,
  `st`, `dc`). Those sit under `extend-aliases`, because `aliases` replaces ruff's defaults.
  flake8-bandit joins one rule at a time, never as `S`. Across the Python repos the family reported
  hundreds of findings, nearly all of them S603 and S607 on subprocess calls a CLI makes on purpose,
  and S101 on every pytest assert. Selecting the family would take an ignore list that grows with
  each repo. The rules selected are the hazards with no deliberate use in the fleet: `exec`, `eval`,
  pickle, an HTTP request with no timeout, md5 or sha1 for security, and TLS verification off. S506
  stays out because it flags `yaml.BaseLoader`, which constructs no objects.
- `golangci.yml` goes to Go repos, and `.sqlfluff` — narrowed and lint-only, so it never reformats —
  wherever a `sql_dialect` is declared.
- **gosec joins `golangci.yml` one rule at a time, under `settings.gosec.includes`, never whole.**
  On 2026-12-25, golangci-lint 2.16.0 ran gosec 2.30.0 alone over the 44 Go modules of the active
  repos and reported 1,696 findings. Of those, 1,310 came from four rules: G304 on a file path
  from a variable, G301 and G306 on a file or directory mode, and G204 on a subprocess started
  with a variable. A CLI does each on purpose, as with ruff's S603. The included rules are the
  hazards that the fleet never commits on purpose. They cover SQL built with a format string, TLS
  verification off, broken ciphers, an HTTP server with no timeout, and an unchecked SSH host key.
  G702 stays out, because it flags a tool that execs itself or `$EDITOR`. G204 reports the same
  line and hides G702's finding, so G702 reads as clean until G204 is excluded. G401, G501 and
  G505 stay out, because md5 and sha1 have uses that a protocol requires, such as a hashed
  `known_hosts` name. Go has no counterpart to Python's `usedforsecurity=False`. G202 stays out,
  because it flags a constant SQL fragment joined to placeholders. A rule joins after the sweep
  that brings every module to zero on it.
- **`rust-toolchain.toml` is the one template the declaration fills.** Its channel is
  `languages.rust.toolchain`, named by the entry's `toolchainOf`. A declaration without one refuses
  every Rust repo, because a channel rustup cannot resolve fails every cargo call there.
- **`.swift-format` is JSON5, so its marker is `// forge-managed`.** swift-format reads its config
  through a JSON5 decoder, and refuses a `#` line. `handWritten` and `settings` read both comment
  spellings. It indents by four spaces, as `swift package init` and Xcode's templates do, and gives
  140 columns, the width the other formatters take.

**`merge_pyproject_tools.py`** merges standard tool sections into pyproject.toml using tomlkit (no Go equivalent for lossless TOML editing). **The standard owns exactly the keys it writes**, recorded as `[tool.forge] managed` in each repo's pyproject, and deletes or forces nothing outside that record. The script's module docstring says why: how the record makes retraction possible, why a key the project set to another value is a conflict rather than overwritten, and why paths are stored as arrays. `write_managed_paths` and `apply_standard` hold the idempotence and convergence reasoning. A conflict comes back `Stale` + `ByHand`, so `check` surfaces it and `apply` cannot reach it. A path whose intermediate segment is not a table is the same answer, because reading it as absent would have adoption replace the segment.

**The merge owns one kind of comment: a block in the words the template puts above one of its tables, or in words an earlier template put there.** `RETIRED_TABLE_COMMENTS` holds the earlier words. `move_forge_comments_above_their_tables` takes each such block out wherever it sits, and writes the template's current block directly above the table. A sync that replaced whole sections left the pyright comment behind as the tail of `[tool.mypy]`, because tomlkit keeps a comment above a header in the table before it. A repo holding none of those lines gets no comment written. A template edit that rewords a comment above a table adds the old words to that map, or every repo keeps them.

**The one thing the merge owns outside `[tool]` is a dev pin.** `devPinnedTools` in `dies/pyproject.go`
lists the tools held at the release their pre-commit hook pins — `HookPinnedVersion`, the same
derivation CI's `uvx` lines take — and the script gets each as `--pin NAME==VERSION`. The pin is
rewritten in every `[dependency-groups]` group and `[project.optional-dependencies]` extra naming
the package, keeping its extras and marker, and added to `[dependency-groups] dev` where none does.
Every other element stays the project's, in order, and `[project] dependencies` is never touched.
Ownership is recorded by name as `[tool.forge] pinned`. It is not gated like a key: the hook
already runs that version at every commit, so a differing dev spec is a second answer to a
question CI settles. A write is followed by a lock wherever the repo keeps a `uv.lock`, so the
lock never lags the spec. Raising the ruff hook rev in the declaration is the whole bump.

**The uv-pre-commit hook's rev is the uv release the hook, CI and forge all run against
`uv.lock`.** A lock records the format `revision` of whichever uv last rewrote it. Two writers at
different releases flip it on every re-lock. `uv lock --check` passes either way. So the lock after
a write runs as `uvx uv@<pin> lock`, never the uv on `PATH`. A lock whose content changes takes that
uv's revision. A lock that changes nothing keeps the revision it found. Where the declaration pins
no uv hook, `Observe` refuses any repo keeping a `uv.lock`, before the merge writes.

**Custom hook markers** — repos with project-specific hooks use these markers in their `.pre-commit-config.yaml`:

```yaml
# > custom:before:file-checks - Description
# > custom:after:vue - Description
# > custom:after:all - Description
```

The generator preserves these across re-runs. A safety check aborts if unrecognized hooks exist without markers.

A custom section naming a repo the versions file declares takes the declared rev on every run, and a
`- <module>@<ref>` item naming a declared module takes the declared version.

A custom hook sharing a standard hook's id replaces that hook whole, so the declared rev and args never
reach it. `check` reports each one as `ByHand` under its own item, and the config still regenerates.

**Every top-level key that `Generate` does not write is the repo's, and the generator writes each
back above `repos:`.** forge writes `fail_fast`, `default_stages`, `exclude` and `repos`. The key a
repo writes is pre-commit.ci's `ci:`. Its `skip` names the hooks CI leaves out, so the list sits
beside the hooks it names rather than in the registry. forge never writes the list.
`RepoTopLevelKeys` places each key with the YAML parser and takes it to the line before the next
key. So a comment or a closing bracket at column zero stays inside the mapping, and a reason for a
skip goes in a comment there. A custom section ends at a top-level key, so a key below `after:all`
is not read into that section and written twice. Where the committed config does not parse, the
die reports it `ByHand` and writes nothing over it, because it cannot tell which keys are the
repo's. pre-commit 4.7.0's `validate-config` accepts `ci:` without a warning.

## CI Standardization System

`ci/blocks/` fragments compose into jobs, and every repo's `.github/workflows/validate.yml` runs
them. It is triggered on `pull_request` and exposed via `workflow_call`, so a release workflow can
`needs:` it. Versions come from the same declaration as the hooks, and the same `# > custom:`
markers preserve repo-specific steps.

**`validate.yml` is a thin caller of the shared `validate-stacks.yml`.** Its one generated job,
`validate`, calls the shared workflow at the release the declaration's `actions` entry pins, as
`@<sha> # <version>`. The stamp moves with that pin, so a new shared validate reaches a repo only
with its rollout. The job passes the repo's facts as inputs and grants the scopes in
`validateScopes`. The paragraphs below describe the jobs the blocks render, which run in the shared
workflow, listed under the caller's as `validate / <name>`.

- **A generated job holding a `before:` section stays whole in the caller, its floors job with
  it.** The section starts the job's test database, installs a tool its tests call, or sets a flag
  they read, and no input of the shared workflow carries steps. The shared workflow gets the other
  components. A kept job runs beside `validate` and lists under its own name. It skips what the
  shared jobs skip: a draft's events, and the workflow's own push run where a release validates
  main. A repo shortens its caller by moving such a section into a self-contained `after:all`
  job, as forge's `dies-with-validators` is.
- **A kept job opens with the main scope's cache restores where its runner is self-hosted**, as the
  shared job does, before its `before:` section. `callerCacheRestoreSteps` calls reusable-workflows'
  `cache-restore` action remotely, at the release `validate` calls, so the caller checks out no
  `.reusable-workflows`. It reads the registry from `vars.HOMELAB_REGISTRY`, because a caller has
  no inputs. `declaredIn` resolves a restore that the shared workflow conditions on
  `inputs.stacks`, golangci-lint's, from the declared components. A caller job that builds Go sets
  `GOFLAGS` to `goBuildFlags`, the shared workflow's value, so its build keys match the go-build
  archive. The `main-caches` call fills what a kept job restores, as the paragraph on
  `warm-main-caches` below says.
- **When the call runs a job that holds an `after:` section, the caller gives the section a job of
  its own, `after-<job>`, beside `validate`.** The section still holds its marker, so a
  regeneration finds it there. The job
  checks the commit out, restores the generated job's caches, and sets up what that job set up
  before its checks. For a component that is the stack's setup block. For python, whose blocks
  install their own tools, it is the steps of the job's own block ahead of `Test`, so a floors
  job's section meets the floors. For the hooks job it is every component's setup, then every step
  of the hooks block ahead of the one naming `{{hook}}`, with the hooks job's restores. That keeps
  the fetch of the base commit, which a section diffing the change reads, and bats, jq, yq and rg.
  The job takes the marker's description as its name, the `after:all` guard, and a cancel job. An
  `after:` section of a kept job stays in that job, after the job's own steps.
- **The hooks job goes to the call unless a `before:hooks` section holds it, or a kept component's
  stack is one the shared hooks job cannot set up for it.** `hooksStayInCaller` decides. The shared
  hooks job sets a stack up only where the call passes a component of that stack. It runs a step
  pinned to `{{dir}}`, such as vue's `npm ci`, only in each passed component's directory.
  go-vet-repo-mod calls `go` from `PATH`, so a repo whose only Go component is kept keeps its hooks
  job.
- **An `after:all` job and an `after-<job>` job start beside `validate`, behind the caller's own
  `already-passed` job.** A called workflow's outputs exist only once every job in it ends. So when
  a guard reads the shared workflow's `passed` output, its job waits for the whole validation. On
  2026-12-27 that put fleet's k3s-in-Docker, ClickHouse and API-spec jobs behind its go and hooks
  jobs. fleet's Release median reached 36 minutes that day. The caller renders `already-passed`
  from the same block wherever it holds such a job. `guardCustomJobs` writes the guard against it,
  and rewrites a `validate` need to it. Where `validate` skips the workflow's own push run,
  `besideValidateTerms` adds that skip to the guard and `callerAlreadyPassedRuns` to the job's own
  `if:`. When a shared job fails, its cancel job cancels `GITHUB_RUN_ID`. That is the caller's run,
  so these jobs stop with it.
- **The caller writes `run-name` and no `concurrency`.** The shared workflow keys its own group to
  the caller's pull request, and a caller sharing its callee's group is canceled as a deadlock.
- **A change to a block or a tool pin reaches a repo's CI in five steps.** forge merges it.
  `forge repos apply shared-validate` writes it into reusable-workflows, which then cuts a release.
  The declaration pins that release and moves the stamp. The rollout writes each caller. A tool
  pin's bump and the new release's pin go in one declaration change. Apart, the hooks would run the
  new release of a tool while the shared jobs ran the old one.
- **The ci die holds back a caller that its pinned release cannot run.** It reads the release's
  file through `Assets.SharedValidate`, and `ci.ReleaseLacks` compares the two. GitHub refuses a
  whole run that passes an undeclared input. A stack that the release runs no job for passes green
  and tests nothing. Where `gh` cannot read the release, the die writes the caller and reports it
  unmeasured.

**`push: main` is emitted only when nothing else covers main, or where the call has caches to fill.**
`ReleaseGatesOnValidate` decides by
reading every other workflow in the repo for a `uses:` naming this one. It reads more than
`release.yml`, because a repo that releases a nested CLI may gate from a file such as
`release-cli.yml`. That is detection against the usual
declared-never-detected rule, deliberately: the failure is someone adding a release gate and
forgetting a flag, which a flag cannot prevent. Every unknown answers false and keeps `push`, so the
failure mode is a duplicate run rather than an unvalidated main. A private repo's caller takes
`push: main` either way where its call has caches to fill, because only that push run fills main's
caches. Where a release gates on such a caller, the `validate` job and every job the caller keeps
skip that push run, through `ownPushRun`, so nothing validates twice. A call has caches to fill
where it passes a hook, or a stack whose job restores a cache, as `fillsMainCaches` reads from
`stackCaches`. The `main-caches` call is passed the kept components and hooks too, so a caller
that keeps every job still has the caches its kept jobs restore to fill.

**Every job skips a draft pull request's events, and `ready_for_review` starts the one tested run.**
Queued workers open their pull requests as drafts, so that the review round comes before CI. The
fixes they push then land before the run that tests them. Every generated job's `if:` holds
`ci.DraftGuard`, inside the guard the next paragraph describes. `pull_request` lists
`ready_for_review` among its types, because the default types never fire when a draft is marked
ready.

**A push whose commit tree a run of this workflow already passed skips every job but
`already-passed`.** A release calls validate on each push to main, and a merged pull request's tree
is usually the one its own run passed. So the first job, `already-passed`, runs only on a push. It
reads GitHub's API for the commit's second parent and for the head of each pull request naming
the commit, which covers a squash. A pull request's run checks out the pull request merged into its
base, not its head. So the workflow's `run-name` writes that merge's sha at the end of the run's
title, and the runs API returns it as `display_title`. A run on a candidate counts where the merge
it records holds the pushed tree, and every job but `already-passed` concluded `success`. A run
recording no merge counts for nothing, and so does a draft's run, which skips every job and still
concludes success. On a repo with hosted runners, every job runs anyway where the push changed a
file that a cache key hashes: `go.sum`, a lock, a manifest, or the pre-commit config. A pull request's
run saves its caches under its own ref, which no other pull request restores from. So that push's
run saves the new key on main, which every later pull request restores. `hostedCacheKeyFiles`
names those files.

Both steps run on `shell: bash`, carry `continue-on-error`, and end before the job's own deadline.
Each read's status is tested apart from jq's, a failed read is named in the log, and `passed`
stays false, so an unknown costs a repeat run. `already-passed` itself still passes, and a caller
with `needs: validate` reads one passed job beside skipped ones as success. chris-birch's deploy
run 51538021974 showed that on 2026-12-24, so no `release.yml` changes. `gitHubTokenScopes` lists
the token scopes the workflow's jobs use, as the union of `workflowScopes` and `cancelJobScopes`.
The read-only block on `already-passed` renders from it. `validateScopes` adds `id-token: write`,
which only the shared workflow's `save-main-caches` asks for, beside `actions: write`. It adds
`packages: read` too, which only the `image-build` job asks for. GitHub checks every called job's
permissions at startup, a skipped job's too, so `GrantValidateCallers` and the thin caller grant
all of `validateScopes`. Neither holds `pull-requests: read`. A called job cannot ask for more than
its caller grants, so where the pull request read is refused, the second parent is the only
candidate.

Every other job needs `already-passed`, and `jobGuard` writes its `if:`. GitHub prepends
`success()` to a condition naming no status function. That would skip every job of a pull request,
where `already-passed` skips. So the guard opens on not-canceled and checks each other need's
success itself. A custom job whose own condition names a status function keeps that function
instead. `always()` would start a job in a canceled run, so it is not used. `guardCustomJobs`
gives each job in a caller's `after:all` section the guard behind the caller's `already-passed`,
with the job's one-line `if:` as its last term, and adds `already-passed` to its `needs:`. It
writes `guardMarker` on the line above, as the
record of that write. A regeneration reads the job's own condition back from the last term under
the marker, so a changed guard replaces the old one whatever the old one said. The one guard
forge wrote with no marker sits in `unmarkedGuards`, frozen as it was written.
`ci/already_passed_test.go` runs the step's script on the shell it names, against a stand-in
`curl` answering from recorded payloads. `ci/shared_validate_test.go` simulates which shared
jobs start on each event, and `ci/workflow_expressions_test.go` which caller jobs do.

**Each rendered job is followed by `cancel-run-after-<job>`, which cancels the run once that job
fails.** GitHub cancels a run's other jobs only inside one matrix, so a failed job would otherwise
leave its siblings holding runners. An `after:all` job is the repo's own text, so forge gives it
none. The cancel job needs its one job and holds `actions: write` as
its only permission. Its one step is the cancel request. Its `if:` is `failure()` and that job's
own `failure` result, because a job's `failure()` also holds once any ancestor fails, and
`already-passed` is every job's ancestor. The workflow's
own `permissions:` is `contents: read` alone, so no job that runs a repo's hooks, tests or install
scripts holds a token that can cancel or re-run a workflow. `cancelJobLines` says why there is one
per job. It takes the hooks job's runner, so on a self-hosted pool whose every seat is taken, the
cancel waits for a seat. A cancel job concludes `skipped` in a run that passed. So
`already-passed` leaves out each job whose name opens with `cancelJobTitlePrefix`. It also leaves
out the caller's `main-caches` job, which skips every pull request's run. In the hooks
job, `GITHUB_TOKEN` reaches only the tflint hook's step, which `callsGitHub` names.

**A newer push to a pull request cancels that pull request's run in progress.** The workflow's
`concurrency` group is keyed to the pull request's number only on its own pull request run. Only
`synchronize` cancels. Marking a draft ready tests the same commit, so its run waits for the
draft's run to end. Cancelling that run would leave a cancelled run on a commit that passed.
Inside a called workflow every `github` value is the caller's, so `github.workflow_ref` is what
tells the two apart. A release, or any other caller, is keyed to its own run id, so nothing
cancels it. A caller's group must differ from validate's, because GitHub cancels a called workflow
that shares its caller's group as a deadlock. `ci/workflow_expressions_test.go` evaluates both
expressions against forge's own `release.yml`.

**CI runs the hooks themselves, never copies of their checks.** A copy is a second spelling of the
check, and the two drift: a CI step pinning a different release, or checking a different scope,
passes what the hook fails. So a stack job holds only what no hook runs — the full test suite where
the hook runs `-short`, govulncheck, cargo-audit, a build — and a stack whose every check is a hook,
such as shell or lua, gets no job.

**One job per declared component with checks of its own**, named `<stack>` at the root or
`<stack>-<dir>` below it, run in parallel so a failure names its module. A declared stack with no CI
block is skipped rather than emitting an empty job. So a docker component runs no job, as forge's
decision `docker-gets-no-ci-block` records: its checks are hooks, hadolint and the compose parse.

**A repo's dev stack and its images get jobs keyed on the registry, never on a component.**
`toolchain.stack_smoke` names the stack's `compose_file` from the repo root, and optionally its
`env_files`, a `command` and a `playwright` directory. The `stack-smoke` job, from
`70-stack-smoke.yml`, installs the pinned Compose and runs `docker compose up --build --wait`. The
env files reach Compose as `COMPOSE_ENV_FILES`, for a compose file that reads a variable with no
default. The job then runs the command under bash, and the Playwright suite in
`mcr.microsoft.com/playwright` at the release that the directory's `package-lock.json` locks. A
directory with no lock of its own is read from the workspace root's, and the install runs there with
`--strict-allow-scripts`, as the vue setup's does. The suite shares the runner's network. The job
prints the stack's logs on any end but a cancel. A self-hosted runner's image holds no npm and no
browser libraries, so the suite runs in Playwright's image on every runner. Each step has a limit of
its own inside the job's. A step past its limit fails and the logs still print, where a job past
its limit is cancelled and prints none.

**An image build names the release job that builds the image, so the release stays the one place
that says how it is built.** Each `toolchain.image_builds` entry names a `workflow` under
`.github/workflows`, `release.yml` by default, and a `job` there. `ci.ReleaseImageBuilds` reads
that job's call of `image-build.yml` for its `image`, `context`, `file`, `target`, `platforms` and
`cache-ref`. The entry's own `build_args` stand in for the release's, which often read a version
that an earlier job computes. The `image-build` job is a matrix over the images that calls
`image-build.yml` with `push: false`. So a broken Dockerfile fails the pull request rather than the
release, whose build runs after it has tagged. Each call reads the cache that the release's push
wrote, which a private package serves only to a token with `packages: read`. The ci die holds
`validate.yml` back with a `ByHand` finding for an entry it cannot build. That covers a missing job,
a job that calls another workflow, and one that sets `context-artifact`, `openbao-build-secrets` or
`github-token-secret`. It also covers a copied value whose expression reads a context other than
`github` or `vars`, which are the two filled where `validate.yml` calls the shared workflow. Such
an image keeps a build of its own.

**Both jobs need a Docker daemon.** A private repo whose own `runner_labels` hold no `docker`
passes their seats as `docker-runs-on`: `[self-hosted, private-ci, docker]`, or `release` on main
where it declares `release_runner_sets`. `DockerChecks` carries both fields into `Generate`, which
refuses a stack smoke with no compose file.

**A component's job waits for its project file.** Each stack's job first reads one file in the
component's directory: `pyproject.toml`, `go.mod`, `Cargo.toml` or `package.json`. A swift job reads
an app's `project.yml` or a package's `Package.swift`. `ci.ProjectFiles` names them. Where none is
present, the ci die files a `ByHand` blocker on `validate.yml` and writes no workflow, as
a missing `.nvmrc` does. New repos often take forge's commit before that file lands. Until it does,
the job fails every push. Leaving out only that job would not keep the run green. The Python hooks
run `uv run` too, and the hooks job's Go and Vue setups read the same files. The next `forge repos
apply`, or the weekly toolchain rollout, writes the workflow once the file lands.

**The Python job runs the pytest that the repo's `uv.lock` holds.** The block carries no
`--with pytest`, because a release there replaces the one a repo locks. `uv run` takes no
`--exclude-newer` either, because uv writes that date into the project's lock. When no group that
`uv sync --all-extras --dev` installs holds pytest, the job fails on `Failed to spawn: pytest`.

**Each Python component gets a second job, `<python job>-floors`, from `31-python-floors.yml`.** It
installs the lock, then runs `uv sync --resolution lowest-direct --all-extras --no-default-groups`.
That moves each direct dependency of the distribution and its extras to the lowest release its
bound admits. The sync is exact, because a package left at its locked release can belong to one the
floors moved: sqlglotc's compiled modules fail to load beside an older sqlglot. pytest and the rest
of the groups then go back at the releases the lock holds, because the floors a group declares are
no claim a user meets. The job exports the lock before the floors sync rewrites it, once with the
groups and once without, and reinstalls each package only the groups brought in. Once the floors
sync ends, the job puts the committed `uv.lock` back. The first sync put that lock's releases in
uv's cache. homelab's tests sync a copy of the lock offline from that cache. Each later step runs
`uv run --no-sync`, because a plain `uv run` would sync the environment back to the lock's releases. The job imports every module of the distribution, from `src/`
or a flat layout, single-file modules included, so an import no test reaches still meets its floor.
It imports them under the lock first, and fails only on a module that imports there and not at the
floors, because a module that needs a package its host provides fails under both. Then it runs the
tests. It runs on the same `UV_PYTHON` as its python job. In a uv workspace that is the newest floor
among the members, so a member that floors lower is not tested at its own Python here. Such a
member needs a job of its own, as sparkxray and doppeldata each carry, because the workspace lock
may hold releases that its Python cannot install. The floors job repeats its python job's `before:`
section without the marker, because that section sets up what the tests need, such as Java or a
token for private dependencies. Extraction then reads only the original, so an edit there survives
the next write. The job's own `before:` and `after:` sections are keyed to its own id.

**A job's name in the run's listing is its block's first line**, with the directory below the root,
so `go-api` lists as `Go tests and vulnerabilities in api`. The id stays the key custom sections and
`needs:` read. Every `uses:` step a block writes carries a name too, because GitHub lists an unnamed
one as the action and its commit.

**A stack's setup block opens both its job and the hooks job.** `NN-<category>-setup.yml` puts on
`PATH` what that stack's hooks call: setup-go for the tekwizely hooks, setup-terraform for
`terraform_validate`, setup-node and `npm ci` for the vue scripts. The hooks job has no directory of
its own, so it carries each component's setup rendered for its directory, once per distinct render.
setup-go exports `GOTOOLCHAIN=local`, under which a second setup-go ignores its go.mod's toolchain
line. So the hooks job exports `auto` before running anything. Only a job's first setup-go restores
the module cache, keyed on every module's go.sum, and only on a hosted runner. A second restore
untars over the files the first wrote and fails on each, as `applyGoCache` says.

**A terraform component declaring `"terraform_cli": "tofu"` runs on OpenTofu, and its stack stays
`terraform`.** Terraform's validate refuses OpenTofu's state encryption block. So that component
takes `65-opentofu-setup.yml` in place of the terraform setup, in its job and the hooks job.
`withTerraformBinary` rewrites each step of the terraform block that runs `terraform` to run `tofu`.
The block keeps the word `terraform`, because check-yaml refuses a value that opens on a
placeholder, and quoting one would change every Terraform repo's workflow. Each
pre-commit-terraform hook rendered for its directory gains `--hook-config=--tf-path=tofu`, which
`withTerraformCLI` writes. tflint and terraform-docs parse the block, so they stay as they are. The
stack keeps its name because the standards and the fleet's audits select a repo by it.
`Component.TerraformBinary` refuses any other value, and the field on another stack.
`config.TerraformCLIError` also refuses two terraform components that declare different values. The
pre-commit-terraform hooks select every `.tf` file in the repo, so one repo runs one binary. A
second render would also suffix hook ids that pre-commit-terraform does not define.

**One more job, `hooks`, runs the hooks from standard blocks that can grade a pushed tree.**
`ci.HooksToRun` reads them from the committed `.pre-commit-config.yaml`, never from the config the
precommit die would write. CI runs the committed file, and the two differ wherever that die is
blocked or not yet applied. A list taken from the owed config would name hooks the file lacks.
`apply` measures the ci die again on a repo where the precommit die wrote, so one apply lands a new
block's hook and the step that runs it. When a repo declares no components and forge maintains its
pre-commit config, its workflow holds this job and `added-findings`. The hooks job runs hooks by id, so a custom
alias sharing an id runs with it. It runs a repo's own custom hooks too, as pre-commit.ci does, so
no repo copies a hook's check into a custom CI step. `precommit.ReadDeclared` reads the config
whole as YAML, because a custom section is laid out by hand. The job drops a hook off the
`pre-commit` stage, and each id under the config's top-level `ci: skip`, pre-commit.ci's own key.
That is where a repo names a hook needing a workstation, such as a running dev stack or a local
editor install, or a tool no declared stack sets up. It is also where a repo names a custom hook
running a suite that one of its stack jobs runs in full, such as a `pytest` hook beside the python
job, because `runInFullByStackJob` names standard hooks only. It also drops refcheck, which runs only at commit. refcheck tests a `~` path against the box. A desk
installs other repos under `~` and a runner does not, so CI fails a line that the commit hook
passed. The hook runs on every commit, so CI's copy adds no check of its own. `Generate` then drops
each hook that `runInFullByStackJob` names for a stack job it emits. The go job's `go test ./...`
holds every test that the go-test-repo-mod hook's `-short` run does.

**Each hook is its own step, `pre-commit run <id>`.** The listing then names the hook that failed and
how long each took, and so do the jobs API and the log archive. `applyHooks` repeats the block's step
naming `{{hook}}` once per hook. One step before them chooses the files and writes the script each
hook's step runs. Every hook step runs after a failed one, so a push reports every failing hook, and
none runs where setup failed. The last step writes each hook's result and seconds to the run's
summary as one table. *Rejected:* running hooks in parallel. Another job ends most runs, so perfectly
parallel hooks end the median run no sooner. A matrix repeats the job's setup for every hook inside
a runner pool capped at a few pods.

**A custom section whose job is gone holds the workflow back.** Custom sections are keyed
`before:<job>` or `after:<job>`, and `Generate` renders one only beside a job it emits, or, for an
`after:` section, in the `after-<job>` job it emits for a job the call runs. A section
keyed to a removed job would vanish on the next write, and it is the one part of the file nothing
else can recreate. `ci.OrphanedSections` names each, and the die reports it `ByHand` against
`validate.yml` until the marker moves to a job that exists, such as `before:hooks`.

**The hooks job checks what the push or pull request changed.** That is what the hooks saw at commit
time, so a finding in a file nobody touched cannot fail a push. A change touching a hook or tool
config, a manifest, a lockfile or a toolchain file is the exception, and the job checks every file.
A new ruff rule or linter release matches no source file's type filter. Scoped to the change, it
would grade nothing, and its findings would land on the next author to touch the code. A change to
`validate.yml` checks every file too. A new hook joins this job only in that change, one apply
after the config that added it, so no other run would check a whole tree with it. The run
script names each file that widens the scope. `applyForgeFiles` fills in the names forge declares,
each of `precommit.ToolConfigs` among them, and the block lists only the rest. A push's base is its `before`. A pull request's run
checks out GitHub's merge ref, and its base is that commit's first parent, read from the commit
object. The pull request's `base.sha` can sit behind that parent, and a diff against it would count
the base branch's later changes as the pull request's. The checkout stays one commit deep and the job
fetches only the base commit. pre-commit falls back to a two-dot diff where two commits share no
history on disk, and refcheck's `--moves` reads the range as one. Where no earlier commit can be
fetched, as on a repo's first push, the job checks every file and says so in a notice.

**Every generated workflow carries one more job, `added-findings`. It fails a change on a high or
critical finding that the base lacks.** It also fails when Trivy cannot read either commit, because
a comparison with one side unread answers nothing. It runs `trivy fs --scanners vuln,misconfig --severity
HIGH,CRITICAL` over the head commit and over the base, each read from git. It keys a finding on its
file, its id, and its package or misconfigured resource. Where the head holds a key more often than
the base, each extra one counts as added. So the job never fails on a finding that the base already
holds. The job gates every stack that has no advisory check of its own. Trivy reads every lock,
Dockerfile, Terraform module and manifest in one pass. govulncheck and cargo-audit stay in their
stack jobs. The base is the hooks job's: the merge ref's first parent on a pull request, or the
push's `before`. Trivy and jq install as `binaries` entries checked by `sha256`, never through an action.
`aquasecurity/trivy-action` below 0.35.0 was compromised.

**The runner names where Trivy's database comes from, never the workflow.** Trivy reads
`TRIVY_DB_REPOSITORY` and `TRIVY_INSECURE` from the environment. A runner on a private network sets
both to name a cache there, so no committed workflow carries its address. A runner that sets neither
reads Trivy's default repositories. When the database does not download, the job passes with a warning
and a line in the run's summary, rather than failing every push while a registry is down. Where a
runner's environment sets `TRIVY_DB_KEPT_DIR`, the job keeps one copy a day there. Every other job
downloads the database into `RUNNER_TEMP`. The tests run the step's own script against a stand-in
`trivy` that answers from a recorded reading.

**`runs-on` follows the repo's declared visibility, through `ci.RunnerFor`.** A private repo takes the
self-hosted pool, because GitHub bills hosted minutes on private repos only. Anything not positively
declared private takes the hosted image, and that direction is the safety property: a fork's pull
request on a public repo runs the fork's code, and a self-hosted runner sits inside a private network.
`TestNoProductionCallerOutsideThisPackageNamesTheSelfHostedRunner` keeps the choice in `RunnersFor`.
A public repo passes the image as a one-item JSON list.

**A generated job asks for seats by label, from the fleet library's runner vocabulary.** forge
holds the labels as constants: `private-ci` for pull request trust, `release` for main, and
`daemon-free` or `docker` for the pod. A private repo's job asks `[self-hosted, private-ci,
daemon-free]`. It passes the shared workflow `runs-on`, `hooks-runs-on`, and a component's own
`runs-on`, each as a JSON list.

- **A private repo's `toolchain.runner_labels` asks for `docker` seats on every generated job.** A
  custom section inside a generated job cannot set that job's `runs-on`, so a section starting a
  container needs the repo to declare `docker`. The hooks job keeps `daemon-free`, because it starts
  no container. `RunnerFor` refuses a label no self-hosted runner carries, and any label on a repo
  not declared private, because GitHub queues such a job for a day with no runner to take it.
- **A component's own `runner_labels` asks for `docker` seats on that component's jobs alone**, its
  floors job among them. `WithComponentLabels` refuses one on a repo not declared private, and one
  beside the repo's own `runner_labels`, which already reach every job. Each refusal names the row.
  `Generate` also refuses a label on a component with no job of its own, such as a shell, docker or
  actions component. Its checks run in the hooks job, so the label would reach no job.
- **`toolchain.release_runner_sets` sends every generated job on main to `release` seats**, in place
  of `private-ci`. `WithReleaseRuns` refuses it on a repo not declared private.
- **No registry field names a scale set.** A hand-written job asks for labels, as a generated one
  does. So the repo's `actionlint.yaml` declares no set's own name, and jactionlint refuses a job
  that names one.

**A swift component's job runs on the hosted macOS image that `runners.macos` pins, and a
package's runs on the hosted Ubuntu image too.** `Runners.WithSwift` gives every swift component
that runner. The ci die tells an app from a package by the `project.yml` in its directory,
`ci.SwiftAppProject`. That is detection against the declared-never-detected rule, deliberately: the
file already says which one the directory is, and a registry field would be a second copy that can
disagree with it. The shared workflow is passed a package twice, once with the macOS `runs-on` and
once without, so its Linux build is tested too. `swift test` builds for the runner's own platform
and compiles no `#if os(iOS)` code. So where `Package.swift` declares iOS, the macOS job also runs
`xcodebuild build` for the iOS Simulator, on the `<name>-Package` scheme where `xcodebuild -list`
offers one, and otherwise on the package's own. Each swift job's name ends with its runner, because
the two entries share a directory. A custom section in such a package's job is refused. A job kept
in the caller is one job on one runner, so keeping it would drop the Linux run without a word. The
section belongs in a self-contained `after:all` job instead. A repo declared private is refused,
because GitHub bills its macOS minutes, and so is a declaration with no `runners.macos`. The swift
setup selects `/Applications/Xcode_<xcode pin>.app` on macOS and unpacks swift.org's archive on
Linux. swift.org is the archive's host, so a mirror that serves github.com alone falls back to it.
It then fails where `swift --version` is not the `swift` pin, so the Xcode pin and the Swift pin
name one release. The archive downloads in seconds on a hosted runner, so no cache holds it.
XcodeGen's zip holds a universal binary, so its one `sha256` serves both architectures. A package's
SwiftPM clones are cached on its `Package.resolved`, which `hostedCacheKeyFiles` names.

**The swift-format hook runs the swift on `PATH`, and refuses one that is not the `swift` pin.**
The formatter ships inside the toolchain, so no hook environment can install it. The hook's
`swift_version="{{pin}}"` line is filled from `binaries` by `ApplyPreCommitPins`, as a CI block's
is. A desk whose Swift moved off the pin then fails the commit with the release named, rather than
linting by a release CI does not run.

`ForeignRunners` accepts a custom job asking for the pool with any label of the vocabulary, or a
set's name. The generated `actionlint.yaml` of every private repo declares every vocabulary label,
because a hand-written job asks for `docker` whatever the generated jobs ask for.

**The hosted image is a pinned release, `runners.hosted` in the declaration.** `ubuntu-latest` moves
to a new release on GitHub's schedule, and a job that passed the day before then fails with nothing
in the repo changed. Both loaders refuse a declaration naming no release, or naming `ubuntu-latest`.
`ApplyWorkflowPins` rewrites `ubuntu-latest` and every `ubuntu-NN.NN` in a hand-written workflow to
the pin, so a matrix and the `if:` reading it move together. It rewrites every `xcode-NN` label to
`runners.macos` the same way. A variant such as `ubuntu-24.04-arm` names a different machine and is
left alone, and so are `macos-` and Windows labels. So is a label right after `:` or `/`, which is
an image tag, and a list naming two distinct labels of one family, which tests several releases on
purpose.

**The die also writes `.github/actionlint.yaml` into every repo it generates CI for**, declaring the
labels jactionlint cannot discover. jactionlint compiles in the hosted images that existed at its
release, so a pin newer than the pinned jactionlint is an unknown label without it. The macOS pin is
declared beside it in every repo, for a hand-written job such as a TestFlight upload. The self-hosted
pool is declared only where the workflow names it. A repo that turns public has the pool taken out; a
hand-written config at `.yaml` or `.yml` is reported and left alone. The die lints against that
config too, and holds back `validate.yml` or a repin it refuses.

**A private repo's config also declares every label in the runner label vocabulary.** The
declaration's `runners.self_hosted_labels` names that file, by a path relative to the declaration.
`LoadFile` reads the name of each entry under its `labels`, and nothing else in the file. So a
hand-written job may ask for any label a set carries, such as `daemon-free` or `release`, with no
registry field naming it. When the declaration names no vocabulary, forge declares only its own
labels. `LoadFile` refuses the declaration where the named file cannot be read or names no label.

**The same config sets `profile: correctness` and makes a private repo's labels strict.**
jactionlint 2's default profile adds security rules. Its `unpinned-uses` rule flags every
first-party action, because forge pins those by tag. jactionlint 1 refuses a `--profile` flag and
ignores the config key. So the key is the one spelling that both releases accept. Both releases
parse the hook's GNU-style arguments, `--color --shellcheck=`. jactionlint 2 accepts any label
beside `self-hosted`. So a private repo's list is strict and names `self-hosted` itself. That
catches a mistyped label before its job queues for a day. Public repos stay loose. Their
hand-written jobs name macOS images and matrix values that forge does not list. The die passes
jactionlint no profile of its own. The die and the hook both read the profile from the repo's lint
config, so a hand-written config without one gets jactionlint 2's default profile in both.

**In a public repo, the die reports any job that asks for a self-hosted runner.** A fork's pull
request would run that job inside the private network. jactionlint 1 refused it, because a public
repo's config declares no pool. jactionlint 2 accepts it. So `ci.SelfHostedJobs` reads each
workflow's `runs-on`, as a label, a list or a group's labels, and the die reports the job `ByHand`.

**The output is `validate.yml`, not `ci.yml`.** `ci.yml` is the name a hand-written pipeline takes
by default, and generating over one would destroy a pipeline nothing could recover. The die refuses
any `validate.yml` lacking the `# forge-toolchain:` header for the same reason.

**The `shared-validate` die renders the same blocks once, into
`datapointchris/reusable-workflows` as `.github/workflows/validate-stacks.yml`.** A caller passes
its facts as inputs, so the jobs live in one file. `ci.GenerateSharedValidate` renders it, and
`ci.SharedWorkflowsRepo` names the one repo the die applies to. `forge repos plan shared-validate`
exits 1 where the committed file differs from the render, and `apply` rewrites it. A file there without
the stamp is reported `ByHand`. What differs from `Generate`:

- **Each fact is an input.** `stacks` lists the repo's stacks, each by the block category that lints
  it, as `precommit.StackToCategory` names it. `components` is an object keyed by that category, each
  component as `{"dir", "runs-on", "uv-python"}`, with `"."` at the root. `hooks` is `HooksToRun`
  less what a stack job runs. `stack-smoke` is the registry's stack smoke as one object, and
  `image-builds` its images as an array, each with kebab-case keys as `components` takes.
  `terraform-cli`, `uv-python`, `runs-on`, `hooks-runs-on`, `docker-runs-on` and `cache-registry`
  carry the rest. Every list arrives as JSON, because a `workflow_call` input holds only a string, a number or
  a boolean. `main-caches-only` is the one boolean.
- **The `image-build` job calls `image-build.yml@v1`, as `ci.ImageBuildWorkflow` names it.** That
  is the release every release job calls, and `ReleaseImageBuilds` refuses a job that calls any
  other. So a pull request's build runs the workflow that the release will run. The declaration pins
  `validate-stacks.yml` alone, so `ApplyWorkflowPins` leaves the line as written. *Rejected:*
  `$/.github/workflows/image-build.yml`, which runs the copy at the caller's pinned release of
  `validate-stacks.yml`. That copy lags `v1` until the caller's next regeneration.
- **`caller-workflow-file` names the caller's own file, `validate.yml` by default.** `already-passed`
  counts a passed run of that workflow, and the concurrency group matches that workflow's own pull
  request runs. A caller whose pull request runs are not these jobs, such as reusable-workflows'
  fixture, names its own file. Otherwise the repo's own `validate.yml` would vouch for jobs it never
  ran.
- **Which stacks run a job, and which set the hooks job up, are read from the blocks.**
  `stackBlocks` walks `config.Stacks` by category, as `Generate` decides both for a component: a
  non-empty checks block runs a job, and a setup block joins the hooks job. A new block reaches the
  shared file with no list to edit.
- **A stack's job is a matrix over that stack's components**, guarded by `stacks`, so each component
  keeps the job and the name `Generate` gives it. docker sets the hooks job up and runs no job.
  The `stack-smoke` job reuses docker's setup, whose Compose install runs wherever `COMPOSE_FILE`
  is set.
  `fillDir`, `fillGoCache` and `jobTitle` take a literal in `Generate` and an expression here, so
  each placeholder and the job name have one owner.
- **The hooks job sets up every component.** A setup step whose `working-directory` is `{{dir}}`
  runs in each component's directory in turn, and every other `{{dir}}` names the first component.
- **One step runs every hook in turn**, because a hook list that arrives as an input cannot be
  written out as steps. Each hook gets a log group, and a failed hook gets an annotation. Both steps
  keep the block step's environment. Only the second, which runs the tflint hooks, keeps its
  `GITHUB_TOKEN`. That keeps the token out of the other hooks' environment and is no fence, because
  the checkout keeps the job's token in `.git/config`.
- **Custom sections have no input**, so a repo's caller keeps each job holding a `before:` section,
  and each `after:` section's own job.
- **Every Go build takes `GOFLAGS=-trimpath`**, as fleet's run pods build, so a pod restoring this
  workflow's Go build cache finds the same build keys. `goBuildFlags` holds the value, and
  `Generate` sets it on each caller job that builds Go.
- **`already-passed` matches each job by its innermost name.** A called workflow's job is listed
  under its caller's, as `validate / validate / <name>` where a release calls the repo's caller.
- **A job whose tools keep a cache restores its main-scope archive where the caller names
  `cache-registry`.**
  `02-cache-restore.yml` checks out reusable-workflows' `cache-restore` and `cache-save` actions at
  `job.workflow_sha`, sparsely, into `.reusable-workflows`. Its restore step repeats once per tool
  that the job reads: `uv` for python and its floors, `go-build` and `go-mod` for go, and
  `pre-commit`, `uv` and the Go tools' caches for hooks. `stackCaches`, `hooksCaches` and
  `mainCaches` in `ci/cache_archives.go` name them, and `mainCaches` is their union. A miss leaves
  the tool an empty directory of the job's own, so the job runs cold. A Go hook builds in the hooks
  job's own Go caches in every repo, because gitleaks is one in a repo that declares no Go. The thin caller passes `${{ vars.HOMELAB_REGISTRY }}` only where
  its jobs run self-hosted. A hosted runner reaches no homelab registry and keeps `actions/cache`.
- **The ci die reports a caller whose caches go through an unset `HOMELAB_REGISTRY`.** GitHub reads
  an unset variable as empty, so every cache step skips and the jobs run cold with nothing failing.
  Where the caller has a `main-caches` job, `ci.CachesThroughRegistryVariable` holds, and the die
  reads the variable through `gh`. A repo without it gets a `ByHand` finding with the
  `gh variable set` line as its fix. The finding names no file, so `validate.yml` is still written.
  forge never sets the variable, because the registry's address is homelab's. GitHub refuses a
  variable read to a token without the variables permission. The fleet App's installation token
  got that 403 from `gh api repos/datapointchris/forge/actions/variables/HOMELAB_REGISTRY` on
  2026-12-27. `RepoVariableIsSetFromGitHub` reports the refusal as unmeasured on the first repo
  that meets it, and reads no other repo's variables in that process.
- **`warm-main-caches` and `save-main-caches` write every main-scope archive on main, and nothing
  else writes one.** Both run only in a call that sets `main-caches-only`, and every other job skips
  that call. The thin caller's `main-caches` job makes the call, only on validate.yml's own push run
  on main. It passes every declared component and hook, the kept ones among them, because a job
  the caller keeps restores the archives its shared job would. A release calling validate.yml
  skips that job, so the release never waits for the
  caches. A caller whose call has no caches to fill gets no such job, because its warm job would
  hold a runner and fill nothing. Its `validate` call still names the registry. The call also takes a concurrency group of its own, so it never waits for the validation
  beside it. The warm job first reads main's head. When main has moved past the run's commit, every
  later step skips. The save job skips too. The newer commit's fill replaces this one, and both jobs
  end green. Otherwise the warm job
  restores, builds each Go component and compiles its tests, syncs each Python component, installs
  each hook's environment, then packs each archive as a run artifact. Each component is guarded on
  its own, so one that fails leaves the next to fill its part. golangci-lint runs over every file
  in a step of its own, with no `continue-on-error`. A lint that fails, on a finding or because it
  could not run, turns the warm job red, so a short lint cache never passes for a full one. The
  packs and the save still run. A full lint of fleet's module writes about 5 MB, which packs to
  about 1.4 MiB, measured with golangci-lint 2.16.0 on 2026-12-27. So an archive of a few MiB is a
  whole cache. The lint's time follows the go-build archive, because golangci-lint loads every
  dependency through `go list -export`. The save job needs the warm job,
  checks out only the cache actions, and pushes each artifact, then deletes it. It is the one job
  that mints an OIDC token, because a job's every step can mint what the job holds. The warm job
  runs the repo's dependencies, its tests' `init` and every hook, so it holds `contents: read` alone.
  `TestEveryCallerGrantsEachScopeTheGeneratedWorkflowNames` fails a save job that runs a step of
  its own. Job-level `continue-on-error` keeps a failed save from failing the run, and no cancel job
  follows either. `TestTheWarmJobRunsEachCommandAsTheJobThatReadsTheCacheWritesIt` holds each
  command the warm block copies to the block of the job that reads that cache.

**`forge repos check` is the pre-rollout gate.** The `precommit` and `ci` dies run jactionlint and
`pre-commit validate-config`, and report what would block a real sync as `ByHand`. Where a validator is
not installed or could not run, the die reports the content as `Unknown` and names the cause. That holds
back no write, because neither tool is required to reconcile a repo. One trap no schema
catches: `defaults.run.working-directory` does not apply to action inputs, so a path in one needs
`{{dir}}`.

**Every pinned version comes from the declaration.** It resolves from `$FORGE_VERSIONS_FILE`, then
the `versions_file` config key, and unset is an error, because forge ships no pins of its own.
`forge toolchain show` prints the path it read.

**The declared pins reach workflows forge did not write.** The `ci` die rewrites the declared action,
the release a downloading action installs, and `go install`, uvx and binary versions in every
hand-written workflow and in every custom section of the generated one, through
`ApplyWorkflowPins`. In a hand-written workflow, `GrantValidateCallers` also adds to each job that
calls `validate.yml` every scope of `validateScopes` that the job lacks. GitHub refuses a called
workflow that asks for more than its caller grants. Nothing else in those files changes. A runtime
version is left alone, because a hand-written matrix may test several on purpose. So is a commit
pin on an action the declaration names by tag alone, because the tag would loosen it.

**A third-party action is used by commit, a first-party one by tag.** An action outside `actions/*`
and `datapointchris/*` declares `sha` beside an exact `version`, and every line naming it becomes `@<sha> # <version>`,
whatever ref it held, so an older commit moves with the declaration. A tag's owner can move it to
other code after review, and a commit cannot move. `actions/*` stays on a major tag: a commit there
is a hand-updated hash on a first-party tool for no gain. A `datapointchris/*` workflow stays on its
exact release, as a `datapointchris/*` hook repo does. GitHub mints that ref into a called job's
`job_workflow_ref`, and homelab's cache roles admit a release there and never a commit. Load refuses a third-party entry without a
full commit, and a commit beside a tag naming no single release, such as `v7`. A release comment
already on the line is replaced, and any other note after the ref is kept whole.

**A commit pins an action's code and nothing it downloads.** setup-uv installs the newest uv,
setup-terraform the newest terraform, and setup-opentofu the newest tofu, unless an input names one.
`downloadingActions` maps each to that input and to the binary its release resolves as, and
`ApplyActionReleaseInputs` fills it on every step naming the action, in a generated workflow or a
hand-written one. uv takes the uv-lock hook's rev. terraform and tofu are `binaries` entries, so a
declaration without one refuses every repo whose setup installs it. A hand-written step without the input gains it, with a `with:` block where it had none. Left
out, the release job builds with a newer tool than the validation it gates on ran. A `with:` written
as a flow mapping is left alone, because a second `with:` key would make the step invalid. So is an
input whose value opens with a `${{ }}` expression, because its author chose where the release comes
from, such as a version read from a Dockerfile.

**The `gomod` die writes both Go directives, from that declaration.** `go` is a floor a consumer
must clear, and `toolchain` is what this build switches up to. A fixed standard library arrives
through the toolchain line, and a floor rises only when the declaration's does, because a raised
floor makes `go install <tool>@latest` skip the module silently on an older Go. The `GoMod` doc
comment in `dies/gomod.go` holds the measurement behind that.

Both numbers come from the declaration's `languages.go`. Bump the toolchain on a standard-library
advisory; `govulncheck` in generated CI is what reports one.

**A floor moves in either direction.** Lowering one is safe for every consumer; raising one excludes
them. No module is floored above the declaration, so nothing in the portfolio is stricter than the
fleet. The declaration carries its own exceptions below the floor, and a retired repo is not drift.

A module already floored at or above the toolchain pin gets no toolchain line, since it would be a
second copy of the same fact — and an existing one there is reported `Undeclared` rather than
deleted, because forge does not remove what it did not put there. Changes are itemized per module
directory, because a triad repo has three and a row saying `go.mod` could not say which.

**The same die pins the golang image in each module's Dockerfiles.** Every `FROM golang:` line in a
declared Go component directory takes the release CI's setup-go reads from the converged go.mod:
the toolchain directive where there is one, and the floor where there is not. The official image
sets `GOTOOLCHAIN=local`, which ignores go.mod's toolchain line. So the tag alone decides what
compiles the shipped binary. A floating `golang:alpine` follows Go's newest release, which no CI
run tested. The rewrite keeps `--platform` and the stage name.

Only a bare release and the `alpine` family are rewritten. The official image publishes a new Go
release only on its newest distro releases, so a variant naming a distro release, such as
`alpine3.22` or `bookworm`, may have no tag for the pin. That variant is reported `ByHand`. So are
a digest, which outranks the tag beside it, and a build-argument tag, which whoever runs the build
fills. `buildGo` reads only the go.mod values `Perform` never rewrites: the `go` line where no
floor is declared, and a toolchain line no pin owes. So the image and go.mod agree whichever
change applies first. A Dockerfile outside a component directory is not read.

The die cannot see the prose above a `FROM` line, so a comment explaining the old tag survives the
rewrite and argues for it. The commit landing a rewrite rewrites that comment too.

A raise made on the day of a Go release can fail the image job until Docker Hub publishes
`golang:<pin>-alpine`. Production keeps the previous image meanwhile.

`Perform` converges the whole module rather than the one directive its `Change` names. A `Change`
carries the file, not the line, and a module can drift on both at once — so the second change for
one `go.mod` arrives after the first settled it and reports `Skipped`.

**The `pyproject` die is separate from `precommit`, and stays that way.** Adopting one better setting
through the full sync means also fanning out whatever the declaration currently pins, to every Python
repo at once. Coupling a cheap change to an expensive one is what stops the cheap change being made.
Its `Observe` is the merge script's own `--check`, whose JSON report carries the unified diff that
becomes the `Change`'s `Patch`, so `forge repos plan pyproject` is the only way to preview a
retraction. `uv run --no-project` stops uv building the repo being edited just to run the script.

**The `precommit` die installs the git hooks for every stage the config declares**, where the registry
declares the repo; an uninstalled stage means those hooks silently never run. On a repo maintained by
the stamp alone, the same stages are measured and reported `ByHand` rather than installed.
`installableStages` reads them from the parsed config, custom sections included, and leaves out
`manual`, which git has no hook for.

**The `openbao-login` die writes `release/with-openbao-login` whole, from `ci/scripts/`, into every
repo declaring `toolchain.openbao_login`.** A CI job logs in to OpenBao before it installs anything,
so no package can carry the login, and a pasted copy drifts. The script's first line is its
interpreter, so `# forge-managed` sits on the second, and `handWritten` reads it there. A copy at
the path without the marker is reported `ByHand`, because forge cannot tell a local fix from a stale
paste. Deleting it lets `apply` write forge's.

## Release

`release.yml` triggers on push to `main` and go-semantic-release creates the tag, because a tag pushed
with `GITHUB_TOKEN` does not retrigger Actions.

## Never write the breaking-change trailer in a commit message

Those two words anywhere in a message cut a major here, and a major on a Go module
with no `/vN` path is an outage: `go install …@latest` stops seeing the tag, every
installed binary is stranded, and recovery is a reinstall on each machine. The
analyzer matches unanchored and ORs past `.semrelrc`, so nothing switches it off.
A commit that merely *discusses* the trailer cuts one too — say "that marker".
Deliberate majors are `chore(release-major)`. Reset procedure and the measurement:
`standards/release.md` § "Never write the breaking-change trailer in a Go repo's
commit message".
