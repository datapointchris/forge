package pins

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/gitenv"
)

// committed makes a git repo holding files at one commit, as a registry
// checkout would be, and returns its registry entry.
func committed(t *testing.T, files map[string]string, toolchain *config.Toolchain) config.Repo {
	t.Helper()
	dir := t.TempDir()
	var names []string
	for rel, body := range files {
		writeFile(t, filepath.Join(dir, rel), body)
		names = append(names, rel)
	}
	gitIn(t, dir, "init", "--quiet")
	gitIn(t, dir, append([]string{"add", "--"}, names...)...)
	gitIn(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "-m", "init")
	return config.Repo{Name: filepath.Base(dir), Path: dir, Status: "active", Toolchain: toolchain}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// at is a slash-separated path under root.
func at(root, rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

func readFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitenv.WithoutRepoTarget(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func mustParse(t *testing.T, spec string) Pin {
	t.Helper()
	pin, err := Parse(spec)
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

// planThenApply runs Plan, requires that it left the checkout as it found it,
// then runs Apply.
func planThenApply(t *testing.T, repo config.Repo, spec string, opts Options) (planned, applied Result) {
	t.Helper()
	pin := mustParse(t, spec)
	planned, err := Plan(t.Context(), repo, pin, opts)
	if err != nil {
		t.Fatalf("plan %s: %v", spec, err)
	}
	if status := gitIn(t, repo.Path, "status", "--porcelain"); status != "" {
		t.Fatalf("plan %s left the checkout changed:\n%s", spec, status)
	}
	applied, err = Apply(t.Context(), repo, pin, opts)
	if err != nil {
		t.Fatalf("apply %s: %v", spec, err)
	}
	return planned, applied
}

const digest = "sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Two postgres majors in one repo are two pins, so only the line the tag sits
// on moves. Every spelling of the same image is one image, and a stage name in
// a FROM is not an image at all. A site already past the tag keeps it, as
// homelab's 16.15 sites must when a bump names 16.14 for its one older site. A
// postgres stage beside a golang one in a Go component's Dockerfile is not the
// gomod die's, so it moves.
func TestAnImageBumpWritesTagAndDigestAtEverySiteOnItsLine(t *testing.T) {
	goBuild := &config.Toolchain{Components: []config.Component{{Stack: "go", Dir: "build"}}}
	ahead := "postgres:16.10-alpine@sha256:" + strings.Repeat("b", 64)
	repo := committed(t, map[string]string{
		"containers/db/docker-compose.yml": "services:\n" +
			"  db:\n    image: postgres:16.4-alpine\n" +
			"  replica:\n    image: \"docker.io/library/postgres:16-alpine\" # follows db\n" +
			"  next:\n    image: postgres:17.2-alpine\n" +
			"  vectors:\n    image: ghcr.io/immich-app/postgres:16\n",
		"k3s-cluster/postgres/server.yaml": "spec:\n  containers:\n    - image: postgres:16.4-alpine@sha256:" + strings.Repeat("a", 64) + "\n",
		"k3s-cluster/postgres/dumps.yaml":  "spec:\n  containers:\n    - image: " + ahead + "\n",
		"build/go.mod":                     "module example.com/build\n\ngo 1.26\n",
		"build/Dockerfile":                 "FROM golang:1.26.1-alpine AS tools\nFROM --platform=$BUILDPLATFORM postgres:16.4-alpine AS postgres\nFROM postgres AS final\n",
	}, goBuild)
	version := "16.9-alpine@" + digest

	planned, applied := planThenApply(t, repo, "image:postgres="+version, Options{})

	if planned.Outcome != Changed || planned.Applied || !strings.Contains(planned.Diff, "+    image: postgres:"+version) {
		t.Errorf("plan = %s applied=%v, diff:\n%s\nwant a change it did not write", planned.Outcome, planned.Applied, planned.Diff)
	}
	if applied.Outcome != Changed || !applied.Applied {
		t.Fatalf("apply = %s applied=%v %+v, want the diff written", applied.Outcome, applied.Applied, applied.Refusals)
	}
	compose := readFile(t, at(repo.Path, "containers/db/docker-compose.yml"))
	for _, want := range []string{
		"    image: postgres:" + version + "\n",
		"    image: \"docker.io/library/postgres:" + version + "\" # follows db\n",
		"    image: postgres:17.2-alpine\n",
		"    image: ghcr.io/immich-app/postgres:16\n",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("the compose file lacks %q:\n%s", want, compose)
		}
	}
	if got := readFile(t, at(repo.Path, "k3s-cluster/postgres/server.yaml")); !strings.Contains(got, "- image: postgres:"+version+"\n") {
		t.Errorf("the manifest reads:\n%s", got)
	}
	if got := readFile(t, at(repo.Path, "build/Dockerfile")); got != "FROM golang:1.26.1-alpine AS tools\nFROM --platform=$BUILDPLATFORM postgres:"+version+" AS postgres\nFROM postgres AS final\n" {
		t.Errorf("the Dockerfile reads:\n%s", got)
	}
	if got := readFile(t, at(repo.Path, "k3s-cluster/postgres/dumps.yaml")); !strings.Contains(got, "- image: "+ahead+"\n") {
		t.Errorf("the site past the tag was moved:\n%s", got)
	}
	left := slices.IndexFunc(applied.Sites, func(s Site) bool { return s.Left != "" })
	held := slices.IndexFunc(applied.Sites, func(s Site) bool { return s.Before == ahead && s.After == ahead })
	if left < 0 || applied.Sites[left].Before != "postgres:17.2-alpine" || held < 0 || len(applied.Sites) != 6 {
		t.Errorf("sites = %+v, want six, the 17.2 one left and the 16.10 one held", applied.Sites)
	}
}

// Each refusal writes nothing, because a bump that moved some sites and not
// others would leave the image at two versions.
func TestAnImageBumpRefusesASiteItCannotWrite(t *testing.T) {
	goCli := &config.Toolchain{Components: []config.Component{{Stack: "go", Dir: "cli"}}}
	for _, tc := range []struct {
		name, spec, site, reason string
		files                    map[string]string
		toolchain                *config.Toolchain
		// bumps is what Bumps answers, which leaves out the lines the gomod
		// die owns because only the declaration names them.
		bumps bool
	}{
		{
			name: "golang in a Dockerfile the gomod die pins",
			spec: "image:golang=1.26.2-alpine@" + digest,
			files: map[string]string{
				"cli/go.mod":         "module example.com/cli\n\ngo 1.26\n",
				"cli/Dockerfile":     "FROM golang:1.26.1-alpine AS build\n",
				"docker-compose.yml": "services:\n  tools:\n    image: golang:1.26.1-alpine\n",
			},
			toolchain: goCli,
			site:      "cli/Dockerfile",
			bumps:     true,
		},
		{
			name:   "a tag a variable fills",
			spec:   "image:ghcr.io/immich-app/immich-server=v2.1.0@" + digest,
			files:  map[string]string{"docker-compose.yml": "services:\n  server:\n    image: ghcr.io/immich-app/immich-server:${IMMICH_VERSION:-release}\n"},
			site:   "docker-compose.yml",
			reason: "${IMMICH_VERSION:-release}",
		},
		{
			// homelab names its runner image as ${homelab_registry}/k3s-runner.
			name: "a name a variable fills, beside a site that spells it",
			spec: "image:registry.example/k3s-runner=2.340.0@" + digest,
			files: map[string]string{
				"k3s/runner.yaml":    "image: ${homelab_registry}/k3s-runner:2.339.0\n",
				"docker-compose.yml": "services:\n  runner:\n    image: registry.example/k3s-runner:2.339.0\n",
			},
			site:   "k3s/runner.yaml",
			reason: "${homelab_registry}/k3s-runner",
		},
		{
			// A controller moved alone past its Flux release crash-loops on CRDs that release lacks.
			name:   "a file its generator marks DO NOT EDIT",
			spec:   "image:ghcr.io/fluxcd/notification-controller=v1.10.2@" + digest,
			files:  map[string]string{"flux-system/gotk-components.yaml": "---\n# This manifest was generated by flux. DO NOT EDIT.\nspec:\n  image: ghcr.io/fluxcd/notification-controller:v1.9.4\n"},
			site:   "flux-system/gotk-components.yaml",
			reason: "DO NOT EDIT",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := committed(t, tc.files, tc.toolchain)
			sites, err := ImageSites(repo.Path, slices.Sorted(maps.Keys(tc.files)))
			if err != nil {
				t.Fatal(err)
			}
			if got := Bumps(sites, mustParse(t, tc.spec).Name); got != tc.bumps {
				t.Errorf("Bumps = %v, want %v", got, tc.bumps)
			}
			result, err := Apply(t.Context(), repo, mustParse(t, tc.spec), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != Refused || result.Applied || len(result.Refusals) != 1 {
				t.Fatalf("result = %s applied=%v refusals=%+v, want one refusal", result.Outcome, result.Applied, result.Refusals)
			}
			if refusal := result.Refusals[0]; refusal.Path != tc.site || !strings.Contains(refusal.Reason, tc.reason) {
				t.Errorf("refusal = %+v, want it at %s naming %s", refusal, tc.site, tc.reason)
			}
			if status := gitIn(t, repo.Path, "status", "--porcelain"); status != "" {
				t.Errorf("a refused bump changed the checkout:\n%s", status)
			}
		})
	}
}

// A caller retrying apply finds the bump already written, and is told so. A
// person's uncommitted edit elsewhere in a file the diff writes is refused
// rather than merged with a diff planned from HEAD.
func TestApplyAnswersFromWhatTheCheckoutHolds(t *testing.T) {
	compose := "services:\n  cache:\n    image: redis:7.2\n  tools:\n    image: busybox:1\n"
	spec := "image:redis=7.4@" + digest

	t.Run("a second apply", func(t *testing.T) {
		repo := committed(t, map[string]string{"docker-compose.yml": compose}, nil)
		if _, first := planThenApply(t, repo, spec, Options{}); !first.Applied {
			t.Fatalf("first apply = %s %+v", first.Outcome, first.Refusals)
		}
		written := readFile(t, at(repo.Path, "docker-compose.yml"))
		second, err := Apply(t.Context(), repo, mustParse(t, spec), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if second.Outcome != Unchanged || second.Applied || len(second.Files) != 1 {
			t.Errorf("second apply = %s applied=%v files=%v %+v, want unchanged", second.Outcome, second.Applied, second.Files, second.Refusals)
		}
		if got := readFile(t, at(repo.Path, "docker-compose.yml")); got != written {
			t.Errorf("the second apply rewrote the file:\n%s", got)
		}
	})

	t.Run("an uncommitted edit elsewhere in the file", func(t *testing.T) {
		repo := committed(t, map[string]string{"docker-compose.yml": compose}, nil)
		edited := strings.Replace(compose, "busybox:1", "busybox:2", 1)
		writeFile(t, at(repo.Path, "docker-compose.yml"), edited)
		for _, run := range []func(context.Context, config.Repo, Pin, Options) (Result, error){Plan, Apply} {
			result, err := run(t.Context(), repo, mustParse(t, spec), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != Refused || result.Applied || len(result.Refusals) != 1 {
				t.Errorf("result = %s applied=%v %+v, want one refusal", result.Outcome, result.Applied, result.Refusals)
			}
		}
		if got := readFile(t, at(repo.Path, "docker-compose.yml")); got != edited {
			t.Errorf("the checkout reads:\n%s", got)
		}
	})
}

// A pin that nothing in the repo holds is absent rather than refused, so a
// caller bumping a lock again after an earlier bump took the package out can
// tell the two apart.
func TestNothingHoldingThePinIsAbsent(t *testing.T) {
	for _, tc := range []struct {
		name, spec, file, content, says string
	}{
		{
			name: "a lock without the package",
			spec: "npm:lodash=4.17.23", file: "package-lock.json",
			content: `{"lockfileVersion": 3, "packages": {"": {}, "node_modules/nuxt": {"version": "4.5.1"}}}`,
			says:    "no package-lock.json in",
		},
		{
			name: "no file naming the image",
			spec: "image:postgres=16.15@" + digest, file: "docker-compose.yml",
			content: "services:\n  cache:\n    image: redis:7.2\n",
			says:    "names the image postgres",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := committed(t, map[string]string{tc.file: tc.content}, nil)
			for _, run := range []func(context.Context, config.Repo, Pin, Options) (Result, error){Plan, Apply} {
				result, err := run(t.Context(), repo, mustParse(t, tc.spec), Options{})
				if err != nil {
					t.Fatal(err)
				}
				if result.Outcome != Absent || result.Applied || len(result.Refusals) != 0 || result.Diff != "" {
					t.Errorf("result = %s applied=%v refusals=%+v, want absent with nothing written", result.Outcome, result.Applied, result.Refusals)
				}
				if got := AbsentFrom(result); !strings.Contains(got, tc.says) {
					t.Errorf("AbsentFrom = %q, want it to say %q", got, tc.says)
				}
			}
		})
	}
}

// uv and cargo each fetch from a package index, so a stand-in for each stands
// on PATH: it records its arguments and moves the version the way the real
// tool would. The real runs are the go and npm tests below.
func TestUvAndCargoAreRunWithThePinnedReleaseAndTheCopyTheyMove(t *testing.T) {
	shims := t.TempDir()
	record := filepath.Join(shims, "args")
	// Each stand-in writes the version after the package's name line in the
	// lock in its directory. uv's spells the name as PEP 503 normalizes it.
	move := `n=${spec%%=*}; v=${spec##*=}; sed -i "/^name = \"$n\"$/{n;s/^version = .*/version = \"$v\"/}" "$lock"`
	writeFile(t, filepath.Join(shims, "uvx"), "#!/bin/sh\necho \"$@\" >> '"+record+"'\nspec=$(printf %s \"${4%%=*}\" | tr 'A-Z_.' 'a-z--')=${4##*==}; lock=uv.lock\n"+move+"\n")
	writeFile(t, filepath.Join(shims, "cargo"), "#!/bin/sh\necho \"$@\" >> '"+record+"'\nspec=${4%@*}=$3; lock=Cargo.lock\n"+move+"\n")
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))

	lock := func(name, version string) string {
		return "version = 1\n\n[[package]]\nname = \"" + name + "\"\nversion = \"" + version + "\"\nsource = { registry = \"https://pypi.org/simple\" }\n"
	}
	for _, tc := range []struct {
		spec, file, body, args, after string
	}{
		{"python:Charset_Normalizer=3.4.4", "api/uv.lock", lock("charset-normalizer", "3.4.2"), "uv@0.12.24 lock --upgrade-package Charset_Normalizer==3.4.4", "3.4.4"},
		{"cargo:itoa=1.0.11", "Cargo.lock", lock("itoa", "1.0.10"), "update --precise 1.0.11 itoa@1.0.10", "1.0.11"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			_ = os.Remove(record)
			repo := committed(t, map[string]string{tc.file: tc.body}, nil)
			_, applied := planThenApply(t, repo, tc.spec, Options{UVVersion: "0.12.24"})
			if applied.Outcome != Changed || !applied.Applied {
				t.Fatalf("apply = %s applied=%v %+v", applied.Outcome, applied.Applied, applied.Refusals)
			}
			if got := strings.Split(strings.TrimSpace(readFile(t, record)), "\n"); len(got) != 2 || got[1] != tc.args {
				t.Errorf("ran %q, want plan and apply each to run %q", got, tc.args)
			}
			if body := readFile(t, filepath.Join(repo.Path, tc.file)); !strings.Contains(body, "version = \""+tc.after+"\"") {
				t.Errorf("%s reads:\n%s", tc.file, body)
			}
		})
	}
}

// A real go against a module proxy the test writes to disk, so the bump and
// tidy run offline.
func TestAGoBumpRunsGoGetAndTidyInTheModuleThatRequiresIt(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	proxy := t.TempDir()
	for _, version := range []string{"v1.0.0", "v1.1.0"} {
		publishGoModule(t, proxy, "example.com/dep", version)
	}
	t.Setenv("GOPROXY", "file://"+proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", "-modcacherw")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")

	module := t.TempDir()
	writeFile(t, at(module, "api/go.mod"), "module example.com/app\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n")
	writeFile(t, at(module, "api/main.go"), "package main\n\nimport _ \"example.com/dep\"\n\nfunc main() {}\n")
	tidy := exec.CommandContext(t.Context(), "go", "mod", "tidy")
	tidy.Dir = filepath.Join(module, "api")
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}
	repo := committed(t, map[string]string{
		"api/go.mod":  readFile(t, at(module, "api/go.mod")),
		"api/go.sum":  readFile(t, at(module, "api/go.sum")),
		"api/main.go": readFile(t, at(module, "api/main.go")),
	}, nil)

	planned, applied := planThenApply(t, repo, "go:example.com/dep=1.1.0", Options{})

	if planned.Outcome != Changed || !slices.Equal(planned.Files, []string{"api/go.mod", "api/go.sum"}) {
		t.Errorf("plan = %s %v, want go.mod and go.sum", planned.Outcome, planned.Files)
	}
	if applied.Outcome != Changed || !applied.Applied {
		t.Fatalf("apply = %s %+v", applied.Outcome, applied.Refusals)
	}
	if body := readFile(t, at(repo.Path, "api/go.mod")); !strings.Contains(body, "require example.com/dep v1.1.0") {
		t.Errorf("go.mod reads:\n%s", body)
	}
}

// publishGoModule writes one module version into a GOPROXY directory.
func publishGoModule(t *testing.T, proxy, path, version string) {
	t.Helper()
	dir := filepath.Join(proxy, path, "@v")
	gomod := "module " + path + "\n\ngo 1.22\n"
	writeFile(t, filepath.Join(dir, version+".mod"), gomod)
	writeFile(t, filepath.Join(dir, version+".info"), `{"Version":"`+version+`","Time":"2024-01-01T00:00:00Z"}`)
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	for name, body := range map[string]string{"go.mod": gomod, "dep.go": "package dep\n"} {
		f, err := archive.Create(path + "@" + version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, version+".zip"), buf.String())
	list, _ := os.ReadFile(filepath.Join(dir, "list"))
	writeFile(t, filepath.Join(dir, "list"), string(list)+version+"\n")
}

// A real npm against a registry the test serves. The lock is written while the
// registry offers only each package's first release, then the later ones are
// published, as a fix is.
func TestAnNpmBumpLeavesPackageJsonsDependenciesAsTheyWere(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not installed")
	}
	registry := newNpmRegistry(t)
	registry.publish("child", "1.0.0", nil)
	registry.publish("pinned", "1.0.0", nil)
	registry.publish("direct", "1.0.0", nil)
	registry.publish("parent", "1.0.0", map[string]string{"child": "^1.0.0"})
	registry.publish("strict", "1.0.0", map[string]string{"pinned": "1.0.0"})
	registry.publish("sharp", "0.34.5", nil)
	registry.publish("sharp", "0.35.5", nil)
	registry.publish("sharp", "0.35.6", nil)
	registry.publish("astro", "1.0.0", map[string]string{"sharp": "^0.35.0"})
	t.Setenv("npm_config_registry", registry.URL+"/")
	t.Setenv("npm_config_cache", t.TempDir())
	t.Setenv("npm_config_userconfig", filepath.Join(t.TempDir(), "npmrc"))

	manifest := "{\n  \"name\": \"app\",\n  \"version\": \"1.0.0\",\n  \"private\": true,\n  \"dependencies\": {\n" +
		"    \"parent\": \"1.0.0\",\n    \"strict\": \"1.0.0\"\n  },\n  \"devDependencies\": {\n    \"astro\": \"1.0.0\",\n    \"direct\": \"~1.0.0\",\n    \"sharp\": \"^0.34.3\"\n  }\n}\n"
	seed := t.TempDir()
	writeFile(t, at(seed, "web/package.json"), manifest)
	install := exec.CommandContext(t.Context(), "npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund")
	install.Dir = filepath.Join(seed, "web")
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("npm install: %v\n%s", err, out)
	}
	lock := readFile(t, at(seed, "web/package-lock.json"))
	registry.publish("child", "1.1.0", nil)
	registry.publish("child", "1.3.0", nil)
	registry.publish("pinned", "1.0.1", nil)
	registry.publish("direct", "1.2.0", nil)

	for _, tc := range []struct {
		name, spec, copy, version string
		manifest                  func(map[string]any) bool
	}{
		{
			"a transitive package at the newest release its parent's range admits", "npm:child=1.3.0", "child", "1.3.0",
			func(m map[string]any) bool { return m["overrides"] == nil },
		},
		{
			// A security fix is rarely the newest patch by the time someone says yes to it.
			"a transitive package below the newest release its parent's range admits", "npm:child=1.1.0", "child", "1.1.0",
			func(m map[string]any) bool { return m["overrides"].(map[string]any)["child"] == "1.1.0" },
		},
		{
			"a transitive package outside its parent's range", "npm:pinned=1.0.1", "pinned", "1.0.1",
			func(m map[string]any) bool { return m["overrides"].(map[string]any)["pinned"] == "1.0.1" },
		},
		{
			"a direct dependency keeps its tilde", "npm:direct=1.2.0", "direct", "1.2.0",
			func(m map[string]any) bool { return m["devDependencies"].(map[string]any)["direct"] == "~1.2.0" },
		},
		{
			"a direct dependency whose newer line another package nests", "npm:sharp=0.35.5", "sharp", "0.35.5",
			func(m map[string]any) bool { return m["devDependencies"].(map[string]any)["sharp"] == "^0.35.5" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := committed(t, map[string]string{"web/package.json": manifest, "web/package-lock.json": lock}, nil)
			_, applied := planThenApply(t, repo, tc.spec, Options{})
			if applied.Outcome != Changed || !applied.Applied {
				t.Fatalf("apply = %s %+v", applied.Outcome, applied.Refusals)
			}

			var written map[string]any
			if err := json.Unmarshal([]byte(readFile(t, at(repo.Path, "web/package.json"))), &written); err != nil {
				t.Fatal(err)
			}
			deps := written["dependencies"].(map[string]any)
			if len(deps) != 2 || deps["parent"] != "1.0.0" || deps["strict"] != "1.0.0" || !tc.manifest(written) {
				t.Errorf("package.json reads %v", written)
			}
			var after npmLockFile
			if err := json.Unmarshal([]byte(readFile(t, at(repo.Path, "web/package-lock.json"))), &after); err != nil {
				t.Fatal(err)
			}
			if got := after.Packages["node_modules/"+tc.copy].Version; got != tc.version {
				t.Errorf("the lock holds %s %s, want %s", tc.copy, got, tc.version)
			}
		})
	}
}

// In a workspace root, the override reaches a copy inside a workspace, and a
// package a workspace declares keeps that workspace's spec prefix. npm 11.15 to
// 11.17 hand no root override into a workspace, so there the bump refuses and
// says so.
func TestAnNpmBumpInAWorkspaceRootMovesTheWorkspacesCopies(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not installed")
	}
	registry := newNpmRegistry(t)
	registry.publish("child", "1.0.0", nil)
	registry.publish("direct", "1.0.0", nil)
	registry.publish("parent", "1.0.0", map[string]string{"child": "^1.0.0"})
	t.Setenv("npm_config_registry", registry.URL+"/")
	t.Setenv("npm_config_cache", t.TempDir())
	t.Setenv("npm_config_userconfig", filepath.Join(t.TempDir(), "npmrc"))

	files := map[string]string{
		"package.json":     "{\n  \"name\": \"app\",\n  \"private\": true,\n  \"workspaces\": [\"web\"]\n}\n",
		"web/package.json": "{\n  \"name\": \"web\",\n  \"version\": \"1.0.0\",\n  \"dependencies\": {\n    \"parent\": \"1.0.0\",\n    \"direct\": \"~1.0.0\"\n  }\n}\n",
	}
	seed := t.TempDir()
	for rel, body := range files {
		writeFile(t, at(seed, rel), body)
	}
	install := exec.CommandContext(t.Context(), "npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund")
	install.Dir = seed
	if out, err := install.CombinedOutput(); err != nil {
		t.Fatalf("npm install: %v\n%s", err, out)
	}
	files["package-lock.json"] = readFile(t, at(seed, "package-lock.json"))
	registry.publish("child", "1.1.0", nil)
	registry.publish("child", "1.3.0", nil)
	registry.publish("direct", "1.2.0", nil)
	version, err := exec.CommandContext(t.Context(), "npm", "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	stopsAtWorkspaces := npmOverrideStopsAtWorkspaces(strings.TrimSpace(string(version)))

	for _, tc := range []struct {
		name, spec, copy, version, root, web string
	}{
		{"a transitive copy inside the workspace", "npm:child=1.1.0", "child", "1.1.0", `"child": "1.1.0"`, `"parent": "1.0.0"`},
		{"a package the workspace declares", "npm:direct=1.2.0", "direct", "1.2.0", `"workspaces"`, `"direct": "~1.2.0"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := committed(t, files, nil)
			_, applied := planThenApply(t, repo, tc.spec, Options{})
			if tc.copy == "child" && stopsAtWorkspaces {
				if applied.Outcome != Refused || len(applied.Refusals) != 1 || !strings.Contains(applied.Refusals[0].Reason, "npm 11.18.0") {
					t.Fatalf("apply under npm %s = %s %+v", strings.TrimSpace(string(version)), applied.Outcome, applied.Refusals)
				}
				return
			}
			if applied.Outcome != Changed || !applied.Applied {
				t.Fatalf("apply = %s %+v", applied.Outcome, applied.Refusals)
			}
			if root := readFile(t, at(repo.Path, "package.json")); !strings.Contains(root, tc.root) || (tc.copy == "direct") == strings.Contains(root, "overrides") {
				t.Errorf("package.json reads %s", root)
			}
			if web := readFile(t, at(repo.Path, "web/package.json")); !strings.Contains(web, tc.web) {
				t.Errorf("web/package.json reads %s", web)
			}
			var after npmLockFile
			if err := json.Unmarshal([]byte(readFile(t, at(repo.Path, "package-lock.json"))), &after); err != nil {
				t.Fatal(err)
			}
			if got := after.Packages["node_modules/"+tc.copy].Version; got != tc.version {
				t.Errorf("the lock holds %s %s, want %s", tc.copy, got, tc.version)
			}
		})
	}
}

// npmRegistry serves packuments and tarballs for the packages a test publishes.
type npmRegistry struct {
	*httptest.Server
	mu       sync.Mutex
	versions map[string]map[string]any
	tarballs map[string][]byte
}

func newNpmRegistry(t *testing.T) *npmRegistry {
	r := &npmRegistry{versions: map[string]map[string]any{}, tarballs: map[string][]byte{}}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		path := strings.TrimPrefix(req.URL.Path, "/")
		if body, ok := r.tarballs[path]; ok {
			_, _ = w.Write(body)
			return
		}
		versions, ok := r.versions[path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		latest := ""
		for version := range versions {
			if c, _ := CompareVersions(version, latest); latest == "" || c > 0 {
				latest = version
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": path, "versions": versions, "dist-tags": map[string]string{"latest": latest}})
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *npmRegistry) publish(name, version string, deps map[string]string) {
	manifest := map[string]any{"name": name, "version": version, "dependencies": deps}
	body, _ := json.Marshal(manifest)
	var buf bytes.Buffer
	zipped := gzip.NewWriter(&buf)
	archive := tar.NewWriter(zipped)
	_ = archive.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(body))})
	_, _ = archive.Write(body)
	_ = archive.Close()
	_ = zipped.Close()
	tarball := buf.Bytes()
	sum512, sum1 := sha512.Sum512(tarball), sha1.Sum(tarball)
	file := name + "/-/" + name + "-" + version + ".tgz"
	manifest["dist"] = map[string]string{
		"tarball":   r.URL + "/" + file,
		"integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum512[:]),
		"shasum":    hex.EncodeToString(sum1[:]),
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.versions[name] == nil {
		r.versions[name] = map[string]any{}
	}
	r.versions[name][version] = manifest
	r.tarballs[file] = tarball
}

func TestCompareVersionsOrdersReleasesAroundTheirSuffixes(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"2.10.0", "2.9.1", 1},
		{"v0.21.0", "v0.20.0", 1},
		{"1.2", "1.2.0", 0},
		{"1.2.3rc1", "1.2.3", -1},
		{"1.2.3.post1", "1.2.3", 1},
		{"1.0.0-beta.2", "1.0.0", -1},
	} {
		if got, ok := CompareVersions(tc.a, tc.b); !ok || got != tc.want {
			t.Errorf("compareVersions(%s, %s) = %d, %v; want %d", tc.a, tc.b, got, ok, tc.want)
		}
	}
}

// A caller that finds a package in a lock asks LockKind which bump writes it, at any depth. A lock
// that no bump writes, such as poetry.lock, names no kind, so the caller pins nothing there.
func TestLockKindNamesTheBumpThatWritesALock(t *testing.T) {
	for file, want := range map[string]Kind{"uv.lock": Python, "web/package-lock.json": Npm, "cli/go.mod": Go, "Cargo.lock": Cargo} {
		if got, ok := LockKind(file); !ok || got != want {
			t.Errorf("LockKind(%q) = %q, %v, want %q", file, got, ok, want)
		}
	}
	for _, file := range []string{"poetry.lock", "yarn.lock", "go.sum"} {
		if got, ok := LockKind(file); ok {
			t.Errorf("LockKind(%q) = %q, want none", file, got)
		}
	}
}
