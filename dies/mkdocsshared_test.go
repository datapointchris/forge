package dies

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/reconcile"
)

func declaresMkDocsAt(dir string) *config.Toolchain {
	return &config.Toolchain{Components: []config.Component{{Stack: config.StackMkDocs, Dir: dir}}}
}

func TestMkDocsSharedWritesBothFilesBesideTheSiteAndRemovesThemWithItsDeclaration(t *testing.T) {
	site := "INHERIT: mkdocs-shared.yml\nsite_name: Site\nhooks:\n  - hooks/extra.py\n  - hooks/cachebust.py\n"
	target := fixture(t, declaresMkDocsAt("."), map[string]string{"mkdocs.yml": site})

	applyAll(t, target, MkDocsShared{})

	for _, name := range mkDocsSharedFiles {
		want := readFile(t, filepath.Join(repoRoot(t), "mkdocs", name))
		if got := readFile(t, target.Path(name)); got != want {
			t.Errorf("%s is not the template", name)
		}
	}
	if changes := reconcile.Assess(t.Context(), target, MkDocsShared{}).Changes; len(changes) != 0 {
		t.Errorf("a written site reads as drift: %+v", changes)
	}

	target.Repo.Toolchain = nil
	applyAll(t, target, MkDocsShared{})
	for _, name := range mkDocsSharedFiles {
		if _, err := os.Stat(target.Path(name)); !os.IsNotExist(err) {
			t.Errorf("%s outlived its declaration: %v", name, err)
		}
	}
}

func TestMkDocsSharedReportsAnUnmarkedCopyAndLeavesItInPlace(t *testing.T) {
	copied := "\"\"\"Append a content hash to every hand-written CSS and JS URL.\"\"\"\n"
	target := fixture(t, declaresMkDocsAt("."), map[string]string{
		"mkdocs.yml":    "INHERIT: mkdocs-shared.yml\n",
		mkDocsCachebust: copied,
	})

	changes := reconcile.Assess(t.Context(), target, MkDocsShared{}).Changes
	var byHand []string
	for _, c := range changes {
		if c.Repair == reconcile.ByHand {
			byHand = append(byHand, c.Item)
		}
	}
	if len(byHand) != 1 || byHand[0] != mkDocsCachebust {
		t.Fatalf("expected one by-hand finding for the unmarked copy, got %+v", changes)
	}
	applyAll(t, target, MkDocsShared{})
	if got := readFile(t, target.Path(mkDocsCachebust)); got != copied {
		t.Errorf("apply overwrote a copy forge did not write:\n%s", got)
	}
}

func TestMkDocsSharedReportsASiteThatWouldNotLoadTheSharedFileWhole(t *testing.T) {
	site := "site_name: Site\nhooks:\n  - hooks/extra.py\nmarkdown_extensions:\n  - toc:\n      permalink: true\n"
	target := fixture(t, declaresMkDocsAt("."), map[string]string{"mkdocs.yml": site})

	var details []string
	for _, c := range reconcile.Assess(t.Context(), target, MkDocsShared{}).Changes {
		if c.Item == mkDocsSiteConfig {
			details = append(details, c.Detail)
		}
	}
	joined := strings.Join(details, "\n")
	for _, want := range []string{"no INHERIT: mkdocs-shared.yml", "markdown_extensions as a list", "hooks list without hooks/cachebust.py"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no finding says %q; got:\n%s", want, joined)
		}
	}
}
