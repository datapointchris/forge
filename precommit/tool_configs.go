package precommit

import "github.com/datapointchris/forge/config"

// ToolConfig is one file deployed whole beside the generated config.
type ToolConfig struct {
	// Asset is the path within the embedded pre-commit tree.
	Asset string
	// Rel is where it lands in the repo.
	Rel string
	// Category gates it; empty means every repo.
	Category string
	// Supersedes are the spellings of this config that the tool reading it
	// resolves ahead of Rel, nearest first, or empty where there are none.
	//
	// A list rather than one name, because these tools search an ordered list
	// of filenames rather than a single one. Any higher-ranked file left in
	// place governs, and forge's config then sits unread with every verb
	// reporting the repo converged. Two active repos hold such a file: one a
	// .markdownlint.jsonc, one a bare .prettierrc.
	Supersedes []string
	// ToolchainOf names the declared language whose toolchain release fills
	// the template's toolchain.Pin, or is empty where the template names no
	// version.
	ToolchainOf string
}

// ToolConfigs are deployed to every repo, or gated on a declared category. The
// precommit die writes them, and CI's hooks job checks every file when one of
// them changes.
//
// The three generic ones are generic because the shell block is: a repo that
// got the hook without .editorconfig would be formatted at shfmt's tab default,
// and one without .shellcheckrc would follow sourced files it cannot resolve.
//
// Every one is a format with a comment syntax, so every one carries forge's
// marker on its first line: `# forge-managed`, or `// forge-managed` in
// .swift-format, whose decoder reads JSON5. markdownlint and prettier are
// configured in YAML rather than JSON for that reason alone: JSON has no
// comment, and a marker key is not a substitute — markdownlint ignores an
// unknown key silently but prettier prints `Ignored unknown option` to stderr
// on every run.
var ToolConfigs = []ToolConfig{
	{
		Asset: "configs/markdownlint.yml", Rel: ".markdownlint.yaml",
		Supersedes: []string{".markdownlint.jsonc", ".markdownlint.json"},
	},
	{Asset: "configs/editorconfig.ini", Rel: ".editorconfig"},
	{Asset: "configs/shellcheckrc.ini", Rel: ".shellcheckrc"},
	{Asset: "configs/golangci.yml", Rel: ".golangci.yml", Category: config.StackGo},
	{Asset: "configs/rustfmt.toml", Rel: "rustfmt.toml", Category: config.StackRust},
	{Asset: "configs/rust-toolchain.toml", Rel: "rust-toolchain.toml", Category: config.StackRust, ToolchainOf: "rust"},
	{
		Asset: "configs/prettierrc.yml", Rel: ".prettierrc.yaml", Category: config.StackVue,
		Supersedes: []string{".prettierrc", ".prettierrc.json"},
	},
	{Asset: "configs/prettierignore.txt", Rel: ".prettierignore", Category: config.StackVue},
	{Asset: "configs/sqlfluff.ini", Rel: ".sqlfluff", Category: "sql"},
	{Asset: "configs/swift-format.json5", Rel: ".swift-format", Category: config.StackSwift},
}

// HookScript is one script a block's local hook runs, deployed whole and
// executable beside the generated config.
type HookScript struct {
	// Asset is the path within the embedded pre-commit tree.
	Asset string
	// Rel is where it lands in the repo, the path the hook's entry names.
	Rel string
	// Category gates it, as it gates the block whose hook runs it.
	Category string
}

// HookScripts are deployed where their category is declared. A script holds
// what an inline entry would make unreadable, and a local hook runs on any
// clone, so the script is committed to the repo rather than read from a path
// outside it.
//
// None is among the files that widen CI's hooks job to every file, because
// each moves only its own hook's result. openapi-breaking runs on every run,
// and CI's go job runs in full the tests go-test-repo-mod picks from.
// pre-commit runs an entry only where it is executable, and the file-checks
// block refuses a file with a shebang that is not, so each is written 0755.
var HookScripts = []HookScript{
	{Asset: "scripts/openapi-breaking", Rel: OpenAPIBreakingScript, Category: openAPICategory},
	{Asset: "scripts/go-test-affected-packages", Rel: GoTestAffectedPackagesScript, Category: config.StackGo},
}
