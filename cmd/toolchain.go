package cmd

import (
	"maps"
	"slices"
	"strings"

	"github.com/datapointchris/goclikit"
	"github.com/fatih/color"
	"github.com/spf13/cobra"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/toolchain"
)

// toolchainCmd reads the pinned-version declaration, and only reads it.
//
// A pin is chosen rather than discovered, so there is no verb here that writes
// one. Resolving "what has upstream released" answers a different question from
// "what do we roll out", and a tool that writes the first into the second turns
// a declaration into a survey of whatever each project happened to tag.
//
// Raising a pin is an edit to the file `versions_file` names, plus a
// `stamp.version` bump, fanned out by `forge repos apply precommit`. Both halves
// matter: the rev is what a repo installs and the stamp is what makes "is this
// repo current" answerable.
var toolchainCmd = goclikit.AsNamespace(&cobra.Command{
	Use:   "toolchain",
	Short: "The pinned tool versions every generated config rolls out",
	Long: `The pinned versions every generated config rolls out, and where they are declared.

  show    what is pinned now, and which file said so

Versions are declared, not discovered. Raise one by editing the file ` + "`show`" + `
names, bumping its ` + "`stamp.version`" + `, then rolling out to one repo before
fanning out:

  forge repos apply precommit -F <repo>

The file is JSON, and forge reads these keys from it:

  stamp.version        the version every generated file is stamped with
  languages            each language's floor and toolchain
  hooks.pins           pre-commit hook repos and their revs
  actions.pins         GitHub Actions and their versions
  tools.pins           Go modules installed as CLIs
  python_tools.pins    PyPI tools run with uvx
  binaries.pins        released executables, with their sha256
  schemas.pins         schema catalogs, at one commit each
  runners              hosted, macos and self_hosted_labels

` + "`fleet machine library clone`" + ` writes one as pinned-versions.json.`,
	Example: `  # What every generated config pins, and the file that declares it
  forge toolchain show`,
})

var toolchainShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Print the manifest version and what it pins",
	Example: `  # Which version a generated pin came from, and the file to raise it in
  forge toolchain show

  # The same, for a script
  forge toolchain show --json`,
	Args: cobra.NoArgs,
	RunE: runToolchainShow,
}

var toolchainShowJSON bool

// declaredPins is what show prints for a caller. A kind with no pins is an
// empty list. Languages is keyed by the language's name, as the declaration is.
type declaredPins struct {
	Version      int                           `json:"version"`
	DeclaredIn   string                        `json:"declared_in"`
	Hooks        []toolchain.Hook              `json:"hooks"`
	Actions      []toolchain.Action            `json:"actions"`
	Tools        []toolchain.Tool              `json:"tools"`
	PythonTools  []toolchain.PythonTool        `json:"python_tools"`
	Binaries     []toolchain.Binary            `json:"binaries"`
	Schemas      []toolchain.Schema            `json:"schemas"`
	Languages    map[string]toolchain.Language `json:"languages"`
	HostedRunner string                        `json:"hosted_runner"`
}

func init() {
	toolchainShowCmd.Flags().BoolVar(&toolchainShowJSON, "json", false, "output as JSON to stdout")
	toolchainCmd.AddCommand(toolchainShowCmd)
	rootCmd.AddCommand(toolchainCmd)
}

func runToolchainShow(cmd *cobra.Command, _ []string) error {
	manifest, err := loadManifest()
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if toolchainShowJSON {
		return encodeJSON(out, declaredPins{
			Version:      manifest.Version,
			DeclaredIn:   config.VersionsPath(),
			Hooks:        append([]toolchain.Hook{}, manifest.Hooks...),
			Actions:      append([]toolchain.Action{}, manifest.Actions...),
			Tools:        append([]toolchain.Tool{}, manifest.Tools...),
			PythonTools:  append([]toolchain.PythonTool{}, manifest.PythonTools...),
			Binaries:     append([]toolchain.Binary{}, manifest.Binaries...),
			Schemas:      append([]toolchain.Schema{}, manifest.Schemas...),
			Languages:    manifest.Languages,
			HostedRunner: manifest.HostedRunner,
		})
	}

	bold := color.New(color.Bold)
	cyan := color.New(color.FgHiCyan)
	dim := color.New(color.Faint)

	row(out, "\n%s %d\n", bold.Sprint("toolchain version"), manifest.Version)
	// A resolved value reports which layer set it. Any file of this shape prints
	// the same numbers, so the path is the only thing tying them to something
	// somebody chose.
	row(out, "%s\n\n", dim.Sprint(config.VersionsPath()))
	for _, hook := range manifest.Hooks {
		if hook.Sha != "" {
			row(out, "  %s %s %s\n", cyan.Sprintf("%-52s", shortRepo(hook.Repo)), hook.Rev, dim.Sprint(hook.Sha))
			continue
		}
		row(out, "  %s %s\n", cyan.Sprintf("%-52s", shortRepo(hook.Repo)), hook.Rev)
	}
	for _, action := range manifest.Actions {
		if action.Sha != "" {
			row(out, "  %s %s %s\n", cyan.Sprintf("%-52s", action.Uses), action.Version, dim.Sprint(action.Sha))
			continue
		}
		row(out, "  %s %s\n", cyan.Sprintf("%-52s", action.Uses), action.Version)
	}
	for _, tool := range manifest.Tools {
		row(out, "  %s %s\n", cyan.Sprintf("%-52s", tool.Module), tool.Version)
	}
	for _, tool := range manifest.PythonTools {
		row(out, "  %s %s %s\n", cyan.Sprintf("%-52s", tool.Name), tool.Version, dim.Sprint("excluding newer than "+tool.ExcludeNewer))
	}
	for _, binary := range manifest.Binaries {
		row(out, "  %s %s\n", cyan.Sprintf("%-52s", binary.Name), binary.Version)
	}
	for _, schema := range manifest.Schemas {
		row(out, "  %s %s %s\n", cyan.Sprintf("%-52s", schema.Name+" schemas"), schema.Version, dim.Sprint(schema.Commit))
	}
	for _, name := range slices.Sorted(maps.Keys(manifest.Languages)) {
		lang := manifest.Languages[name]
		if lang.Floor != "" {
			row(out, "  %s %s\n", cyan.Sprintf("%-52s", name+" floor"), lang.Floor)
		}
		if lang.Toolchain != "" {
			row(out, "  %s %s\n", cyan.Sprintf("%-52s", name+" toolchain"), lang.Toolchain)
		}
	}
	row(out, "  %s %s\n", cyan.Sprintf("%-52s", "hosted runner"), manifest.HostedRunner)
	row(out, "\n")
	return nil
}

func shortRepo(url string) string {
	return strings.TrimPrefix(strings.TrimPrefix(url, "https://github.com/"), "https://")
}

// loadManifest reads the declaration through the same resolution the dies get
// in loadAssets, so `show` cannot report pins the generators would not use.
func loadManifest() (*toolchain.Toolchain, error) {
	return loadVersions()
}
