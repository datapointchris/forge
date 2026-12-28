package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// DataDir is forge's own XDG data directory: $XDG_DATA_HOME/forge, or
// ~/.local/share/forge where that is unset.
func DataDir() (string, error) {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "forge"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "share", "forge"), nil
}

// StateDir is forge's own XDG state directory: $XDG_STATE_HOME/forge, or
// ~/.local/state/forge where that is unset. Run history goes here: forge
// writes it, nobody edits it, and it is not a database forge answers from.
func StateDir() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "forge"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "forge"), nil
}

// DefaultReposPath is where the registry lives on a machine that says nothing
// about it, in forge's own data directory.
//
// A generic tool must not carry a fleet-specific path, which is why this one
// resolves its own. Where the registry is actually maintained is the machine's
// to state, in the config's repos_registry — see ReposPath.
func DefaultReposPath() string {
	dir, err := DataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "repos.json")
}

// Repo is one target: a name, where it lives, and what forge needs to know to
// generate for it.
//
// Every field carries both tags. The registry is JSON and forge's own config is
// YAML, and yaml.v3's default of lowercasing the Go name silently disagrees with
// the JSON spelling on any multi-word field — sql_dialect arrives as nil rather
// than failing. Tagging all of them makes the two formats checkable instead of
// coincidental.
type Repo struct {
	Name        string `json:"name"        yaml:"name"`
	Path        string `json:"path"        yaml:"path"`
	Status      string `json:"status"      yaml:"status"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
	// Owner is the GitHub owner, required on every entry because a bare name
	// does not identify a repository — the registry holds entries whose names are
	// also common upstream project names, and filtering on the name alone admitted
	// an upstream crate under the same label as the local clone of it.
	//
	// It is not a marker that the repo is somebody else's. Reading it as one is
	// what Reference below exists to replace.
	Owner string `json:"owner,omitempty" yaml:"owner,omitempty"`
	// Visibility is "public" or "private", and decides which runner a generated
	// workflow may name. Read it through IsPrivate rather than comparing here:
	// the two spellings of the same test are not equivalent, because an absent
	// value has to fall on the public side.
	Visibility string `json:"visibility,omitempty" yaml:"visibility,omitempty"`
	// Reference marks a third-party clone, read for its patterns and never
	// worked in, and excluded from every implicit sweep. LoadSyncerConfig
	// derives it by comparing Owner against the registry's own owner; it is not
	// a declared field, so a Repo built as a literal has to set it.
	Reference bool `json:"-" yaml:"-"`
	// Toolchain declares what forge's generators need to know about the repo.
	// Declared rather than detected: five different conventions for "where the
	// Go service lives" exist across the portfolio, and facts like the SQL
	// dialect are not derivable from the layout at all.
	Toolchain *Toolchain `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`
	// Binary is the command this repo installs for a person to run, declared on
	// every entry that has one and absent where it has none. Declared for the
	// same reason Toolchain is: a Go CLI has no standard place to state its
	// binary name, and a reader of the registry should not have to find one.
	Binary string `json:"binary,omitempty" yaml:"binary,omitempty"`
}

// IsPrivate reports whether this repo may name a self-hosted runner.
//
// A pull request from a fork on a public repo runs the fork's own code on
// whatever runner it lands on, and a self-hosted runner sits inside a private
// network. So the two ways of writing this test are not equivalent: comparing
// against "private" puts an unreadable value on the public side, and comparing
// against "public" puts it on the side that executes a stranger's code. Only
// the first is safe, and having it in one place is what stops the second from
// being written at a call site.
//
// The registry the fleet ships declares the field on every entry. Another
// machine's registry need not, which is the case this default is for.
func (r Repo) IsPrivate() bool {
	return r.Visibility == "private"
}

// Toolchain is a repo's declared build surface.
type Toolchain struct {
	Components []Component `json:"components,omitempty" yaml:"components,omitempty"`
	// SQLDialect is the sqlfluff dialect for the repo's .sql files.
	// Empty means the repo has no SQL worth linting.
	SQLDialect string `json:"sql_dialect,omitempty" yaml:"sql_dialect,omitempty"`
	// ShellcheckDisable are rules this repo turns off in its deployed
	// .shellcheckrc, each with the reason it does not apply.
	//
	// The shared config carries no disables and should not: they hid six real
	// SC2155s per repo. But "never disable anything" is not a standard either —
	// a provisioning repo's deploy scripts interpolate local variables into
	// remote ssh commands dozens of times, which is what those scripts are for,
	// and SC2029 flags every one. The choice was between an inline suppression at
	// every call site and a lie, so this is the third option: declared once, in
	// the registry, with a reason attached, visible to anyone reading what the
	// repo asks for.
	ShellcheckDisable []ShellcheckException `json:"shellcheck_disable,omitempty" yaml:"shellcheck_disable,omitempty"`
	// RunnerLabels are added to the self-hosted pool on every job the ci die
	// generates, such as "docker" where a custom section inside a generated
	// job starts a container. The die writes that job's runs-on, so the
	// section cannot ask for the label itself. Declared on a private repo only,
	// and each one a label the pool's runners carry. Component.RunnerLabels
	// reaches one component's jobs instead.
	RunnerLabels []string `json:"runner_labels,omitempty" yaml:"runner_labels,omitempty"`
	// ReleaseRunnerSets says runs on main take release seats, so a release
	// never waits behind pull request CI. Each generated job then asks for the
	// release label in place of private-ci on main. Declared on a private repo
	// only.
	ReleaseRunnerSets bool `json:"release_runner_sets,omitempty" yaml:"release_runner_sets,omitempty"`
	// OpenBaoLogin says a job in this repo logs in to OpenBao, so the
	// openbao-login die writes release/with-openbao-login into it. Nothing in a
	// workflow reliably says so: the login may sit in a script it calls.
	OpenBaoLogin bool `json:"openbao_login,omitempty" yaml:"openbao_login,omitempty"`
	// Exclude is a regex emitted as pre-commit's top-level exclude, for paths
	// whose content is invalid on purpose. logsift keeps a tree of deliberately
	// broken files to generate real hook output for its pattern tests; every
	// file-shaped hook fails on them, and fail_fast only hid that behind the
	// first one. Excluding per hook would mean naming the same path in a dozen
	// generated blocks, and the repo is the only thing that knows the tree is
	// fixtures rather than source.
	Exclude string `json:"exclude,omitempty" yaml:"exclude,omitempty"`
	// ComposeProjects are compose files Docker Compose merges into one project
	// and interpolates from a committed env file. The docker block parses each
	// compose file alone with interpolation off, because the .env a file reads
	// is gitignored. That parse cannot see a malformed ${VARIABLE} or a
	// required one the env file leaves unset, and a declared project can.
	ComposeProjects []ComposeProject `json:"compose_projects,omitempty" yaml:"compose_projects,omitempty"`
	// OpenAPISpecs are the OpenAPI documents a reader outside the repo
	// imports. The openapi-breaking hook fails a change to one that breaks a
	// reader of the copy at the base. Declared, because no layout says which
	// JSON file is a published contract.
	OpenAPISpecs []OpenAPISpec `json:"openapi_specs,omitempty" yaml:"openapi_specs,omitempty"`
	// StackSmoke is the dev stack that validation brings up whole and drives,
	// because a component's job tests no route through the stack's proxy or a
	// page in a browser. Declared, because a repo may keep several compose
	// files and only one of them is the dev stack.
	StackSmoke *StackSmoke `json:"stack_smoke,omitempty" yaml:"stack_smoke,omitempty"`
	// ImageBuilds name images the repo's release builds, each by the release
	// job that builds it. Validation builds each without a push, so a broken
	// Dockerfile fails the pull request rather than the release, whose build
	// runs after it has tagged.
	ImageBuilds []ImageBuild `json:"image_builds,omitempty" yaml:"image_builds,omitempty"`
}

// StackSmoke is one compose stack brought up with `docker compose up --build
// --wait`, then driven by Command, by the Playwright suite in Playwright, or by
// both, in that order.
type StackSmoke struct {
	// ComposeFile is the dev stack's compose file, from the repo root.
	ComposeFile string `json:"compose_file" yaml:"compose_file"`
	// Command runs under bash from the repo root once every service is up and
	// healthy, such as a curl of the stack's published port.
	Command string `json:"command,omitempty" yaml:"command,omitempty"`
	// Playwright is the directory, from the repo root, holding the Playwright
	// project. The package-lock.json there, or the workspace root's, pins
	// @playwright/test, and the suite runs in Playwright's own image at that
	// release.
	Playwright string `json:"playwright,omitempty" yaml:"playwright,omitempty"`
	// EnvFiles are the env files docker compose reads, from the repo root, in
	// order. A later file's value wins. A compose file that reads a variable
	// with no default needs one, such as a test secret kept in the repo.
	EnvFiles []string `json:"env_files,omitempty" yaml:"env_files,omitempty"`
}

// ImageBuild names one image the release builds, by the release job that
// builds it. Validation reads that job's image-build.yml call for the image,
// its context, Dockerfile, target, platforms and cache. So the release stays
// the one place that says how the image is built.
type ImageBuild struct {
	// Workflow is the release workflow's file name under .github/workflows.
	// Empty is release.yml.
	Workflow string `json:"workflow,omitempty" yaml:"workflow,omitempty"`
	// Job is the job in Workflow that calls image-build.yml for this image.
	Job string `json:"job" yaml:"job"`
	// BuildArgs are validation's own build arguments, each as NAME=value. A
	// release's arguments often read a version that an earlier job computes,
	// and a pull request's run has no such job.
	BuildArgs []string `json:"build_args,omitempty" yaml:"build_args,omitempty"`
}

// OpenAPISpec is one published OpenAPI document.
type OpenAPISpec struct {
	// Path is the document, relative to the repo's root.
	Path string `json:"path" yaml:"path"`
	// ReleaseTags is a glob naming the tags that release the document to its
	// readers, such as "client/v*". Where a run names no base commit, as a
	// hand-started release does, the newest of them stands in. Empty means such
	// a run compares nothing.
	ReleaseTags string `json:"release_tags,omitempty" yaml:"release_tags,omitempty"`
	// ComparePushesWithRelease compares a push with the newest of ReleaseTags
	// rather than the commit the push moved from. It suits a repo whose push
	// releases the document, because a push compared with the one before it
	// passes a break that the run before refused.
	ComparePushesWithRelease bool `json:"compare_pushes_with_release,omitempty" yaml:"compare_pushes_with_release,omitempty"`
}

// ComposeProject is one `docker compose --env-file <EnvFile> -f <file>...`,
// with Files in the order Compose merges them.
type ComposeProject struct {
	Files   []string `json:"files"    yaml:"files"`
	EnvFile string   `json:"env_file" yaml:"env_file"`
}

// ShellcheckException is one disabled rule and why it does not apply here.
// Reason is not optional: an undocumented disable is indistinguishable from
// one nobody has re-examined since, which is how the previous configs drifted.
type ShellcheckException struct {
	Rule   string `json:"rule"   yaml:"rule"`
	Reason string `json:"reason" yaml:"reason"`
}

// Component is one buildable unit: a stack and the directory it lives in.
// A repo can hold several of the same stack — an api/ and a cli/ that are both
// Go modules, deliberately isolated from each other.
type Component struct {
	Stack string `json:"stack" yaml:"stack"`
	Dir   string `json:"dir"   yaml:"dir"`
	// TerraformCLI names the binary a terraform component's hooks and CI run in
	// place of terraform. OpenTofu is the one value, because Terraform's validate
	// refuses OpenTofu's state encryption block. The stack stays terraform,
	// since the standards and the fleet's audits select a repo by its stack.
	TerraformCLI string `json:"terraform_cli,omitempty" yaml:"terraform_cli,omitempty"`
	// RunnerLabels are added to the self-hosted pool on this component's
	// generated jobs alone, such as "docker" where its tests start a container.
	// Every other job keeps the repo's own seats, so a job that starts no
	// container keeps off the Docker seats. Declared on a private repo only, on
	// a component with a job of its own, and never beside the repo's own
	// RunnerLabels, which already reach every job.
	RunnerLabels []string `json:"runner_labels,omitempty" yaml:"runner_labels,omitempty"`
}

// The stacks a component can declare and forge acts on. A block category that
// lints one stack carries the stack's name, so the category tables use these too.
const (
	StackActions    = "actions"
	StackDocker     = "docker"
	StackGo         = "go"
	StackKubernetes = "kubernetes"
	StackLua        = "lua"
	StackMkDocs     = "mkdocs"
	StackNode       = "node"
	StackPython     = "python"
	StackRust       = "rust"
	StackSwift      = "swift"
	StackTerraform  = "terraform"
	StackVue        = "vue"
)

// Stacks lists every stack a component can declare, as the constants above
// name them.
var Stacks = []string{StackActions, StackDocker, StackGo, StackKubernetes, StackLua, StackMkDocs, StackNode, StackPython, StackRust, StackSwift, StackTerraform, StackVue}

// OpenTofu is the TerraformCLI that runs a terraform component on OpenTofu.
const OpenTofu = "tofu"

// TerraformBinary is the binary a terraform component's checks run. It refuses
// a TerraformCLI that no setup block installs, and one on another stack.
func (c Component) TerraformBinary() (string, error) {
	switch {
	case c.TerraformCLI == "":
		return "terraform", nil
	case c.Stack != StackTerraform:
		return "", fmt.Errorf("terraform_cli is declared on a %s component, and only a terraform component runs one", c.Stack)
	case c.TerraformCLI != OpenTofu:
		return "", fmt.Errorf("terraform_cli %q names no binary forge installs; it takes %q", c.TerraformCLI, OpenTofu)
	}
	return OpenTofu, nil
}

// TerraformCLIError refuses a component whose TerraformBinary refuses, and two
// terraform components that run different binaries. pre-commit-terraform's
// hooks cover the whole repo, so one repo's terraform components share one.
func TerraformCLIError(components []Component) error {
	var first *Component
	for i, component := range components {
		if _, err := component.TerraformBinary(); err != nil {
			return err
		}
		if component.Stack != StackTerraform {
			continue
		}
		if first == nil {
			first = &components[i]
			continue
		}
		if component.TerraformCLI != first.TerraformCLI {
			return fmt.Errorf("the terraform components in %q and %q declare different terraform_cli values, and pre-commit-terraform's hooks cover the whole repo with one binary", first.Dir, component.Dir)
		}
	}
	return nil
}

// Stacks returns the distinct stacks across a repo's components.
func (t *Toolchain) Stacks() []string {
	if t == nil {
		return nil
	}
	seen := make(map[string]bool)
	var stacks []string
	for _, component := range t.Components {
		if !seen[component.Stack] {
			seen[component.Stack] = true
			stacks = append(stacks, component.Stack)
		}
	}
	return stacks
}

type SyncerConfig struct {
	Owner       string   `json:"owner"`
	Host        string   `json:"host"`
	SearchPaths []string `json:"search_paths"`
	Repos       []Repo   `json:"repos"`
}

// LoadSyncerConfig reads the registry at path. It adds no sentence about the path
// to a read error, because the caller knows which layer chose the path and says
// both once.
func LoadSyncerConfig(path string) (*SyncerConfig, error) {
	expanded, err := ExpandTilde(path)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, err
	}

	var cfg SyncerConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing it as JSON: %w", err)
	}

	for i := range cfg.Repos {
		cfg.Repos[i].Path, err = ExpandTilde(cfg.Repos[i].Path)
		if err != nil {
			return nil, fmt.Errorf("expanding path for repo %s: %w", cfg.Repos[i].Name, err)
		}
		cfg.Repos[i].Reference = isReference(cfg.Owner, cfg.Repos[i].Owner)
	}

	slices.SortFunc(cfg.Repos, func(a, b Repo) int {
		return strings.Compare(a.Name, b.Name)
	})

	return &cfg, nil
}

// isReference reports whether an entry belongs to someone other than whoever
// the registry is a registry of. A file declaring no owner marks nothing, which
// keeps exemplar-repos.json — every entry a different owner, no file owner —
// from reading as entirely reference or entirely not.
func isReference(fileOwner, repoOwner string) bool {
	if fileOwner == "" || repoOwner == "" {
		return false
	}
	return !strings.EqualFold(fileOwner, repoOwner)
}

func ExpandTilde(path string) (string, error) {
	if !strings.HasPrefix(path, "~") {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("getting home directory: %w", err)
	}

	if path == "~" {
		return home, nil
	}

	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:]), nil
	}

	// ~otheruser/... is not supported
	return "", fmt.Errorf("expanding ~user paths is not supported: %s", path)
}

// LoadRepos reads the registry from wherever this machine keeps it: the
// config's repos_registry, else DefaultReposPath. --config still beats both.
//
// The path is a config key rather than a symlink into forge's data directory,
// because a link made by hand on each machine is reported by nothing. A path
// compiled in would make this tool specific to one deployment; a path it is
// told keeps it generic, and it is the answer the other readers of this
// registry give.
//
// A config that cannot be read is not an error. It is optional by design, and
// failing here would break every machine that keeps its registry exactly where
// forge expects it — the case that needs no config at all.
func LoadRepos() (*SyncerConfig, error) {
	return LoadSyncerConfig(ReposPath())
}

// ReposPath is the registry this machine reads, ignoring the --config flag,
// which is the caller's to apply. The order is $FORGE_REPOS_REGISTRY, then the
// config's repos_registry, then DefaultReposPath.
//
// No rung reads a variable a shell profile sets, because a process that
// sources no profile never sees it, so the rung would be empty in every
// unattended run. The config file is the machine layer and it reaches every
// process. A file more than one tool reads is named in config; only a tool's
// own default belongs in its binary.
//
// Expanded here as well as in LoadSyncerConfig, because `forge config` stats
// what this returns to say whether the registry is present. A literal ~ would
// report a file that is there as missing, which is the one question that
// command exists to answer.
func ReposPath() string {
	path, _ := ReposPathWithLayer()
	return path
}

// ReposPathWithLayer is ReposPath together with the layer that answered:
// "$FORGE_REPOS_REGISTRY", "repos_registry in <config>", "$XDG_DATA_HOME" or
// "default". `forge config` prints the pair, because a registry read from
// somewhere unexpected looks like an empty one until something names the layer.
func ReposPathWithLayer() (path, layer string) {
	declared, layer := declaredPath("FORGE_REPOS_REGISTRY", "repos_registry",
		func(cfg *Config) string { return cfg.ReposRegistry })
	if declared != "" {
		return declared, layer
	}
	if os.Getenv("XDG_DATA_HOME") != "" {
		return DefaultReposPath(), "$XDG_DATA_HOME"
	}
	return DefaultReposPath(), "default"
}

// VersionsPath is where this machine keeps the version declaration:
// $FORGE_VERSIONS_FILE, then versions_file in forge's config, then "" when
// neither names one. forge ships no pins, so callers refuse the empty answer.
func VersionsPath() string {
	path, _ := VersionsPathWithLayer()
	return path
}

// VersionsPathWithLayer is VersionsPath together with the layer that answered:
// "$FORGE_VERSIONS_FILE" or "versions_file in <config>", and "" for both where
// neither names a file.
func VersionsPathWithLayer() (path, layer string) {
	return declaredPath("FORGE_VERSIONS_FILE", "versions_file",
		func(cfg *Config) string { return cfg.VersionsFile })
}

// declaredPath reads a path the machine declares: the variable first, then the
// key in forge's config. A config that cannot be read declares nothing. The
// path comes back expanded, and "" with no layer where neither declares one.
func declaredPath(variable, key string, fromConfig func(*Config) string) (path, layer string) {
	declared, layer := os.Getenv(variable), "$"+variable
	if declared == "" {
		if cfg, err := LoadConfig(DefaultConfigPath()); err == nil {
			declared, layer = fromConfig(cfg), key+" in "+DefaultConfigPath()
		}
	}
	if declared == "" {
		return "", ""
	}
	expanded, err := ExpandTilde(declared)
	if err != nil {
		return declared, layer
	}
	return expanded, layer
}
