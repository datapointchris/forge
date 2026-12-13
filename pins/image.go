package pins

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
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

// bumpImage writes `<tag>@<digest>` at every site in the repo that names the
// image: an `image:` line in a YAML file, and a Dockerfile's FROM.
//
// When the bump cannot write one site, it refuses the whole bump, so the image
// never moves at some of its sites and not at others. A tag built from a
// variable is such a site, and so is golang in a Dockerfile that the gomod die
// pins. Where several sites name
// the image, a site on another release line keeps its tag: two postgres majors
// in one repo are two pins.
func bumpImage(w *workspace) error {
	want := canonicalImage(w.pin.Name)
	owned, err := dies.GoModPinnedDockerfiles(reconcile.Target{Repo: w.repo})
	if err != nil {
		return err
	}
	files, err := w.tracked("*.yml", "*.yaml", "*.yml.j2", "*.yaml.j2", "Dockerfile", "Dockerfile.*", "*.Dockerfile")
	if err != nil {
		return err
	}
	tag, _, _ := strings.Cut(w.pin.Version, "@")

	type found struct {
		file  string
		lines []string
		at    int
		ref   imageRef
		write func(string) string
	}
	var sites []found
	for _, rel := range files {
		dockerfile := isDockerfile(path.Base(rel))
		if !dockerfile && !strings.Contains(rel, ".y") {
			continue
		}
		body, err := os.ReadFile(w.path(rel))
		if err != nil {
			return err
		}
		lines := strings.Split(string(body), "\n")
		re := yamlImageRE
		if dockerfile {
			re = fromRE
		}
		stages := map[string]bool{}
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
			if templated(ref.name) || canonicalImage(ref.name) != want {
				continue
			}
			site := found{file: rel, lines: lines, at: i, ref: ref}
			prefix, rest := m[1], m[3]
			site.write = func(to string) string { return prefix + ref.name + ":" + to + rest }
			sites = append(sites, site)
			switch {
			case dockerfile && slices.Contains(owned, rel):
				w.refuse(rel, i+1, "the gomod die pins this FROM line to the Go release that languages.go.toolchain names in the declaration, so its next apply would revert the bump; raise languages.go.toolchain instead")
			case templated(ref.tag):
				w.refuse(rel, i+1, fmt.Sprintf("the tag is %s, which whatever fills it decides; write a literal tag here, or bump what fills it", ref.tag))
			}
		}
	}

	if len(sites) == 0 {
		w.refuse("", 0, fmt.Sprintf("no YAML file or Dockerfile in %s names the image %s", w.repo.Name, w.pin.Name))
	}
	if len(w.result.Refusals) > 0 {
		return nil
	}
	if !imageVersionRE.MatchString(w.pin.Version) {
		return fmt.Errorf("%w: an image pin is <tag>@sha256:<digest>, the tag with the index digest it resolved to, and %q is not", ErrSpelling, w.pin.Version)
	}

	several := len(sites) > 1
	written := map[string][]string{}
	onLine := 0
	for _, site := range sites {
		record := Site{Path: site.file, Line: site.at + 1, Before: site.ref.reference(), After: site.ref.reference()}
		if several && !sameImageLine(site.ref.tag, tag) {
			record.Left = "tag " + site.ref.tag + " on another release line"
			w.site(record)
			continue
		}
		onLine++
		record.After = site.ref.name + ":" + w.pin.Version
		w.site(record)
		if site.ref.tag+"@"+site.ref.digest != w.pin.Version {
			site.lines[site.at] = site.write(w.pin.Version)
			written[site.file] = site.lines
		}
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

// canonicalImage is an image name as Docker resolves it, so `postgres`,
// `library/postgres` and `docker.io/library/postgres` are one image. A first
// part with a dot or a colon, or localhost, is a registry.
func canonicalImage(name string) string {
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

// sameImageLine says whether two tags share a release line: the same first
// number, and the same variant once its digits are dropped, so 16.4-alpine3.21
// and 16.9-alpine3.22 share one and 16-bookworm does not. A tag with no number
// to read, such as latest, sits on no line. A requested tag with none moves
// every site.
func sameImageLine(have, want string) bool {
	wantParts, wantRest, wantOK := parseVersion(want)
	if !wantOK {
		return true
	}
	haveParts, haveRest, haveOK := parseVersion(have)
	return haveOK && haveParts[0] == wantParts[0] && imageVariant(haveRest) == imageVariant(wantRest)
}

var variantDigitsRE = regexp.MustCompile(`[\d.]+`)

func imageVariant(rest string) string { return variantDigitsRE.ReplaceAllString(rest, "") }

// isDockerfile matches the three spellings docker build takes by convention,
// leaving out BuildKit's Dockerfile.dockerignore.
func isDockerfile(name string) bool {
	if strings.HasSuffix(name, ".dockerignore") {
		return false
	}
	return name == "Dockerfile" || strings.HasPrefix(name, "Dockerfile.") || strings.HasSuffix(name, ".Dockerfile")
}
