package dies

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/reconcile"
)

const (
	// mkDocsSharedConfig is the file a site's mkdocs.yml inherits, beside it.
	mkDocsSharedConfig = "mkdocs-shared.yml"
	// mkDocsCachebust is the hook mkDocsSharedConfig names, by the path MkDocs
	// resolves from the site's mkdocs.yml.
	mkDocsCachebust = "hooks/cachebust.py"
	// mkDocsSiteConfig is the site's own config, which forge reads and never writes.
	mkDocsSiteConfig = "mkdocs.yml"
)

// mkDocsSharedFiles are the files the die writes beside each site's mkdocs.yml,
// each at its path within the embedded mkdocs tree. The tree also holds the
// hook's test, which no site gets.
var mkDocsSharedFiles = []string{mkDocsSharedConfig, mkDocsCachebust}

// mkDocsSharedLists are the lists in mkDocsSharedConfig. MkDocs replaces a list
// that the site's file also writes, so a site restating one keeps every entry.
var mkDocsSharedLists = [][]string{{"hooks"}, {"theme", "features"}}

// MkDocsShared writes the theme, features, hooks and Markdown extensions every
// docs site shares, and the content-hash hook they name, beside the mkdocs.yml
// of each declared mkdocs component.
//
// A site loads them with MkDocs' INHERIT, which merges its own file over the
// shared one. So each copy of these blocks across repos is one template here,
// and a site's mkdocs.yml holds only its own keys. The merge replaces a list
// whole, so the die reads the site's file too, and reports one that would drop
// a shared entry. It reports a site that does not inherit the file as well,
// because the file is then written and never read.
//
// A copy at either path without the marker is reported rather than replaced,
// because forge cannot tell a local edit from a stale paste.
type MkDocsShared struct{}

func (MkDocsShared) Name() string { return "mkdocs-shared" }

func (MkDocsShared) Description() string {
	return "Write " + mkDocsSharedConfig + " and " + mkDocsCachebust + " beside the mkdocs.yml of every declared mkdocs component, report a mkdocs.yml that does not inherit them whole, and remove them where the declaration is withdrawn."
}

func (MkDocsShared) Tags() []string {
	return []string{"mkdocs", "docs", "theme", "hooks", "standardization"}
}

// mkDocsSharedFile is one shared file at one site.
type mkDocsSharedFile struct {
	declared bool
	// handWritten is a file at the path without forge's marker.
	handWritten bool
	file        generatedFile
}

// mkDocsSite is one declared site's own config, as read.
type mkDocsSite struct {
	rel    string
	exists bool
	text   string
}

type mkDocsSharedState struct {
	files []mkDocsSharedFile
	sites []mkDocsSite
	// shared is the embedded mkDocsSharedConfig, which the site checks read.
	shared string
}

func (s mkDocsSharedState) Summary() string {
	if len(s.sites) == 0 {
		return "declares no mkdocs component"
	}
	return fmt.Sprintf("%d mkdocs site(s) inherit %s", len(s.sites), mkDocsSharedConfig)
}

// mkDocsDirs are the declared site directories, and the root where no site is
// declared there, so a file forge wrote at the root is withdrawn with its
// declaration. A site moved out of another directory leaves its files to a
// person, because nothing then names that directory.
func mkDocsDirs(toolchain *config.Toolchain) (declared []string, all []string) {
	if toolchain != nil {
		for _, component := range toolchain.Components {
			if component.Stack == config.StackMkDocs && !slices.Contains(declared, component.Dir) {
				declared = append(declared, component.Dir)
			}
		}
	}
	all = slices.Clone(declared)
	if !slices.Contains(all, ".") {
		all = append(all, ".")
	}
	return declared, all
}

func (MkDocsShared) Observe(_ context.Context, t reconcile.Target) (reconcile.Observation, error) {
	shared, err := fs.ReadFile(t.Assets.MkDocs, mkDocsSharedConfig)
	if err != nil {
		return nil, fmt.Errorf("reading the embedded %s: %w", mkDocsSharedConfig, err)
	}
	state := mkDocsSharedState{shared: string(shared)}

	declared, all := mkDocsDirs(t.Repo.Toolchain)
	for _, dir := range all {
		isDeclared := slices.Contains(declared, dir)
		for _, name := range mkDocsSharedFiles {
			rel := path.Join(dir, name)
			entry := mkDocsSharedFile{declared: isDeclared}
			if handWritten(t.Repo.Path, rel) {
				entry.handWritten = true
				entry.file = generatedFile{rel: rel}
				state.files = append(state.files, entry)
				continue
			}
			want := ""
			if isDeclared {
				content, err := fs.ReadFile(t.Assets.MkDocs, name)
				if err != nil {
					return nil, fmt.Errorf("reading the embedded %s: %w", name, err)
				}
				want = string(content)
			}
			entry.file = readGenerated(t.Repo.Path, rel, want)
			state.files = append(state.files, entry)
		}
		if isDeclared {
			site := readGenerated(t.Repo.Path, path.Join(dir, mkDocsSiteConfig), "")
			state.sites = append(state.sites, mkDocsSite{rel: site.rel, exists: site.exists, text: site.have})
		}
	}
	return state, nil
}

func (MkDocsShared) Diff(_ reconcile.Target, observed reconcile.Observation) ([]reconcile.Change, error) {
	state, ok := observed.(mkDocsSharedState)
	if !ok {
		return nil, fmt.Errorf("mkdocs-shared: unexpected observation %T", observed)
	}

	var changes []reconcile.Change
	for _, entry := range state.files {
		if entry.handWritten {
			if entry.declared {
				changes = append(changes, blockerWithFix(entry.file.rel,
					fmt.Sprintf("%s has no %s line; expected the file forge writes", entry.file.rel, managedMark),
					fmt.Sprintf("delete %s, then run `forge repos apply mkdocs-shared`", entry.file.rel)))
			}
			continue
		}
		if change, ok := entry.file.change(); ok {
			changes = append(changes, change)
		}
	}

	var shared yaml.Node
	if err := yaml.Unmarshal([]byte(state.shared), &shared); err != nil {
		return nil, fmt.Errorf("parsing the embedded %s: %w", mkDocsSharedConfig, err)
	}
	for _, site := range state.sites {
		changes = append(changes, siteInheritanceFindings(site, &shared)...)
	}
	return changes, nil
}

// siteInheritanceFindings reports what keeps a site's mkdocs.yml from loading
// the shared file whole.
func siteInheritanceFindings(site mkDocsSite, shared *yaml.Node) []reconcile.Change {
	if !site.exists {
		return []reconcile.Change{blocker(site.rel, "missing file: "+site.rel)}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(site.text), &doc); err != nil {
		return []reconcile.Change{blocker(site.rel, fmt.Sprintf("%s does not parse: %s", site.rel, err))}
	}

	var findings []reconcile.Change
	if inherit := documentValue(&doc, "INHERIT"); inherit == nil || inherit.Value != mkDocsSharedConfig {
		findings = append(findings, blockerWithFix(site.rel,
			fmt.Sprintf("%s has no INHERIT: %s; expected it to load the shared theme, hooks and extensions", site.rel, mkDocsSharedConfig),
			fmt.Sprintf("add `INHERIT: %s` to %s and delete each block it restates", mkDocsSharedConfig, site.rel)))
	}
	if extensions := documentValue(&doc, "markdown_extensions"); extensions != nil && extensions.Kind == yaml.SequenceNode {
		findings = append(findings, blocker(site.rel,
			fmt.Sprintf("%s has markdown_extensions as a list; expected a mapping, because a list replaces every shared extension", site.rel)))
	}
	for _, key := range mkDocsSharedLists {
		own := documentValue(&doc, key...)
		if own == nil || own.Kind != yaml.SequenceNode {
			continue
		}
		base := documentValue(shared, key...)
		if base == nil {
			continue
		}
		var dropped []string
		for _, item := range base.Content {
			if !slices.ContainsFunc(own.Content, func(n *yaml.Node) bool { return n.Value == item.Value }) {
				dropped = append(dropped, item.Value)
			}
		}
		if len(dropped) > 0 {
			findings = append(findings, blocker(site.rel,
				fmt.Sprintf("%s has a %s list without %s; expected every entry %s lists, because a site's list replaces it",
					site.rel, strings.Join(key, "."), strings.Join(dropped, ", "), mkDocsSharedConfig)))
		}
	}
	return findings
}

// documentValue follows keys down from a document's top-level mapping, and
// returns nil where one is absent or the node above it is not a mapping.
func documentValue(doc *yaml.Node, keys ...string) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	node := doc.Content[0]
	for _, key := range keys {
		node = mappingValue(node, key)
	}
	return node
}

func (d MkDocsShared) Perform(ctx context.Context, t reconcile.Target, change reconcile.Change) (reconcile.Outcome, error) {
	observed, err := d.Observe(ctx, t)
	if err != nil {
		return reconcile.Outcome{}, err
	}
	state, ok := observed.(mkDocsSharedState)
	if !ok {
		return reconcile.Outcome{}, fmt.Errorf("mkdocs-shared: unexpected observation %T", observed)
	}

	for _, entry := range state.files {
		file := entry.file
		if file.rel != change.Item {
			continue
		}
		switch {
		case entry.handWritten:
			return reconcile.Outcome{Change: change, Status: reconcile.Refused, Message: "a hand-written copy appeared since the plan measured it"}, nil
		case file.retracting():
			if err := removeGenerated(t.Repo.Path, file); err != nil {
				return reconcile.Outcome{}, err
			}
			return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "removed"}, nil
		case !file.wanted() || file.matches():
			return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
		}
		if err := writeGenerated(t.Repo.Path, file); err != nil {
			return reconcile.Outcome{}, err
		}
		return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: "written"}, nil
	}
	return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "no longer part of the plan"}, nil
}
