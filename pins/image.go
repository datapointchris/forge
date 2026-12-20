package pins

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/datapointchris/forge/dies"
	"github.com/datapointchris/forge/reconcile"
)

var (
	// yamlImageRE is an `image:` key in a compose file, a k3s manifest or a
	// workflow, with the reference quoted or bare and a comment kept after it.
	yamlImageRE = regexp.MustCompile(`^(\s*(?:-\s+)?image:\s*["']?)([^"'\s#]+)(.*)$`)
	// fromRE is a Dockerfile's FROM, with its --platform flag kept in front.
	fromRE = regexp.MustCompile(`(?i)^(\s*FROM\s+(?:--platform=\S+\s+)?)(\S+)(.*)$`)
	// stageRE is the stage name a FROM line declares, which a later FROM may
	// build from in place of an image.
	stageRE = regexp.MustCompile(`(?i)^\s*FROM\s.*\s+AS\s+(\S+)\s*$`)
	// imageVersionRE is an image pin's only form: a tag, then the index digest
	// it resolved to.
	imageVersionRE = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
)

// ImageFiles are the patterns, at any depth, of the tracked files that a bump
// of an image reads.
var ImageFiles = []string{"*.yml", "*.yaml", "*.yml.j2", "*.yaml.j2", "Dockerfile", "Dockerfile.*", "*.Dockerfile"}

// ImageSite is one line of a repo's file that names an image. It is an
// `image:` key in a YAML file, or a Dockerfile's FROM that names no earlier
// stage.
type ImageSite struct {
	Path       string
	Line       int
	Dockerfile bool
	// Name, Tag and Digest split the reference as the line spells it.
	Name, Tag, Digest string
	// Text is the whole line, which holds a templated reference whole where
	// Name stops at its first space.
	Text string
	// Generated is true where the file's header says DO NOT EDIT, as a
	// generator writes it.
	Generated bool

	prefix, rest string
}

// generatedHeaderLines is how many of a file's first lines a generator's DO
// NOT EDIT marker may sit in. Flux writes it on line 2 of gotk-components.yaml.
const generatedHeaderLines = 5

func generatedFile(lines []string) bool {
	for _, line := range lines[:min(len(lines), generatedHeaderLines)] {
		if strings.Contains(line, "DO NOT EDIT") {
			return true
		}
	}
	return false
}

func (s ImageSite) reference() string { return imageRef{s.Name, s.Tag, s.Digest}.reference() }

// Templated says whether a variable fills the site's name or its tag, so the
// file alone names no version of any image there.
func (s ImageSite) Templated() bool { return templated(s.Name) || templated(s.Tag) }

// ImageSites reads each of files, relative to root, and answers every image
// site in them, in file order. It reads YAML files and Dockerfiles only, and
// starts no process, so a caller lists the files itself, as a bump lists
// those git tracks that match ImageFiles.
func ImageSites(root string, files []string) ([]ImageSite, error) {
	var sites []ImageSite
	for _, rel := range files {
		dockerfile := dies.IsDockerfileName(path.Base(rel))
		if !dockerfile && !strings.Contains(rel, ".y") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			return nil, err
		}
		re := yamlImageRE
		if dockerfile {
			re = fromRE
		}
		stages := map[string]bool{}
		lines := strings.Split(string(body), "\n")
		generated := generatedFile(lines)
		for i, line := range lines {
			m := re.FindStringSubmatch(line)
			fromStage := len(m) == 4 && stages[strings.ToLower(m[2])]
			if stage := stageRE.FindStringSubmatch(line); dockerfile && len(stage) == 2 {
				stages[strings.ToLower(stage[1])] = true
			}
			if len(m) != 4 || fromStage {
				continue
			}
			ref := splitImageRef(m[2])
			sites = append(sites, ImageSite{
				Path: rel, Line: i + 1, Dockerfile: dockerfile,
				Name: ref.name, Tag: ref.tag, Digest: ref.digest, Text: line, Generated: generated,
				prefix: m[1], rest: m[3],
			})
		}
	}
	return sites, nil
}

// Bumps says whether a bump of the image name finds a site among sites and
// refuses at none of them before it reads the version. It leaves out the
// golang FROM lines the gomod die sets, because only a repo's declaration
// names those.
func Bumps(sites []ImageSite, name string) bool {
	matched, refusals := sitesNaming(sites, name, nil)
	return len(matched) > 0 && len(refusals) == 0
}

// sitesNaming answers each site that names the image, and each refusal that
// stops a bump of it before the version is read. A templated name refuses when
// its literal tail may be the image. A site of the image refuses when a
// variable fills its tag, or when the gomod die owns its FROM line.
func sitesNaming(sites []ImageSite, name string, owned map[dies.GoModLine]bool) (matched []ImageSite, refusals []Refusal) {
	want := CanonicalImage(name)
	for _, site := range sites {
		if templated(site.Name) {
			if templatedTail(site.Name) == path.Base(want) {
				refusals = append(refusals, Refusal{Path: site.Path, Line: site.Line, Reason: fmt.Sprintf("the image name is %s, which whatever fills it decides, so it may name %s; write the name here, or bump what fills it", site.Name, name)})
			}
			continue
		}
		if CanonicalImage(site.Name) != want {
			continue
		}
		matched = append(matched, site)
		switch {
		case site.Dockerfile && owned[dies.GoModLine{Path: site.Path, Line: site.Line}]:
			refusals = append(refusals, Refusal{Path: site.Path, Line: site.Line, Reason: "the gomod die sets this FROM line's Go release from the declaration's languages.go, so its next run reverts the bump or reports it as drift; raise languages.go instead"})
		case templated(site.Tag):
			refusals = append(refusals, Refusal{Path: site.Path, Line: site.Line, Reason: fmt.Sprintf("the tag is %s, which whatever fills it decides; write a literal tag here, or bump what fills it", site.Tag)})
		case site.Generated:
			refusals = append(refusals, Refusal{Path: site.Path, Line: site.Line, Reason: "the file's header says DO NOT EDIT, so its generator decides this image beside the rest of what it writes, and its next run reverts a bump; move the generator's version instead"})
		}
	}
	return matched, refusals
}

// bumpImage writes `<tag>@<digest>` at every site in the repo that names the
// image: an `image:` line in a YAML file, and a Dockerfile's FROM.
//
// When the bump cannot write one site, it refuses the whole bump, so the image
// never moves at some of its sites and not at others. Three kinds of site
// refuse: a tag built from a variable, a name built from one that may be this
// image, and a golang FROM line whose release the gomod die sets. Where several
// sites name the image, a site on another release line keeps its tag: two
// postgres majors in one repo are two pins. A site already past the tag keeps
// its own, so the bump never moves one down.
func bumpImage(w *workspace) error {
	pinnedLines, err := dies.GoModPinnedFromLines(reconcile.Target{Repo: w.repo})
	if err != nil {
		return err
	}
	owned := map[dies.GoModLine]bool{}
	for _, line := range pinnedLines {
		owned[line] = true
	}
	files, err := w.tracked(ImageFiles...)
	if err != nil {
		return err
	}
	all, err := ImageSites(w.dir, files)
	if err != nil {
		return err
	}
	sites, refusals := sitesNaming(all, w.pin.Name, owned)
	w.result.Refusals = append(w.result.Refusals, refusals...)
	tag, _, _ := strings.Cut(w.pin.Version, "@")

	if len(sites) == 0 && len(w.result.Refusals) == 0 {
		w.absent()
		return nil
	}
	if len(w.result.Refusals) > 0 {
		return nil
	}

	several := len(sites) > 1
	written := map[string][]string{}
	onLine := 0
	for _, site := range sites {
		record := Site{Path: site.Path, Line: site.Line, Before: site.reference(), After: site.reference()}
		if several && !sameImageLine(site.Tag, tag) {
			record.Left = "tag " + site.Tag + " on another release line"
			w.site(record)
			continue
		}
		onLine++
		if c, ordered := CompareVersions(site.Tag, tag); ordered && c > 0 {
			w.site(record)
			continue
		}
		record.After = site.Name + ":" + w.pin.Version
		w.site(record)
		if site.Tag+"@"+site.Digest == w.pin.Version {
			continue
		}
		lines, read := written[site.Path]
		if !read {
			body, err := os.ReadFile(w.path(site.Path))
			if err != nil {
				return err
			}
			lines = strings.Split(string(body), "\n")
		}
		lines[site.Line-1] = site.prefix + site.Name + ":" + w.pin.Version + site.rest
		written[site.Path] = lines
	}
	if onLine == 0 {
		w.refuse("", 0, fmt.Sprintf("no site naming %s sits on %s's release line", w.pin.Name, tag))
	}
	if len(w.result.Refusals) > 0 {
		return nil
	}
	for rel, lines := range written {
		info, err := os.Stat(w.path(rel))
		if err != nil {
			return err
		}
		if err := os.WriteFile(w.path(rel), []byte(strings.Join(lines, "\n")), info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

// imageRef is one image reference split into its parts, as a site spells them.
type imageRef struct{ name, tag, digest string }

func (r imageRef) reference() string {
	ref := r.name
	if r.tag != "" {
		ref += ":" + r.tag
	}
	if r.digest != "" {
		ref += "@" + r.digest
	}
	return ref
}

// splitImageRef splits `name[:tag][@digest]`. The tag starts at the first colon
// after the name's last slash, because a colon before it is a registry's port
// and one after it may sit inside a variable's default, as in
// `server:${VERSION:-release}`.
func splitImageRef(ref string) imageRef {
	var parts imageRef
	ref, parts.digest, _ = strings.Cut(ref, "@")
	name := ref
	if i := strings.IndexAny(name, "${"); i >= 0 {
		name = name[:i]
	}
	start := strings.LastIndex(name, "/") + 1
	if i := strings.Index(ref[start:], ":"); i >= 0 {
		ref, parts.tag = ref[:start+i], ref[start+i+1:]
	}
	parts.name = ref
	return parts
}

// CanonicalImage is an image name as Docker resolves it, so `postgres`,
// `library/postgres` and `docker.io/library/postgres` are one image. A first
// part with a dot or a colon, or localhost, is a registry.
func CanonicalImage(name string) string {
	first, rest, nested := strings.Cut(name, "/")
	switch {
	case !nested:
		return "docker.io/library/" + name
	case first == "localhost" || strings.ContainsAny(first, ".:"):
		if first == "index.docker.io" {
			first = "docker.io"
		}
		if first == "docker.io" && !strings.Contains(rest, "/") {
			return "docker.io/library/" + rest
		}
		return first + "/" + rest
	default:
		return "docker.io/" + name
	}
}

// templated says whether a part of a reference comes from a variable that a
// shell, Compose, a Dockerfile ARG or a Jinja template fills.
func templated(part string) bool {
	return strings.Contains(part, "$") || strings.Contains(part, "{{")
}

// templatedTail is the literal last path segment of a templated name, after its
// last variable: k3s-runner in ${registry}/k3s-runner. A name that ends in a
// variable has none.
func templatedTail(name string) string {
	tail := name[strings.LastIndex(name, "}")+1:]
	return tail[strings.LastIndex(tail, "/")+1:]
}

// ImageLine is the release line of a tag: its first number, then its
// variant with the digits dropped. So 16.4-alpine3.21 and 16.9-alpine3.22 sit
// on 16-alpine, and 16-bookworm on 16-bookworm. A tag with no number to read,
// such as latest, sits on no line, and ok is false.
func ImageLine(tag string) (line string, ok bool) {
	parts, rest, ok := ParseVersion(tag)
	if !ok {
		return "", false
	}
	return strconv.Itoa(parts[0]) + variantDigitsRE.ReplaceAllString(rest, ""), true
}

// sameImageLine says whether two tags share a release line. A requested tag
// on no line moves every site.
func sameImageLine(have, want string) bool {
	wantLine, ok := ImageLine(want)
	if !ok {
		return true
	}
	haveLine, ok := ImageLine(have)
	return ok && haveLine == wantLine
}

var variantDigitsRE = regexp.MustCompile(`[\d.]+`)
