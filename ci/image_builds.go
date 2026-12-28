package ci

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/datapointchris/forge/config"
)

// ImageBuildWorkflow is the reusable workflow that builds an image, at the
// major release every release job calls. The shared image-build job calls it
// there too, so validation builds with the workflow that the release runs.
const ImageBuildWorkflow = SharedWorkflowsRepo + "/.github/workflows/image-build.yml@v1"

// defaultReleaseWorkflow is the workflow an image_builds entry names when it
// names none.
const defaultReleaseWorkflow = "release.yml"

// ImageBuild is one image as validation builds it. Image, Context, File,
// Target, Platforms and CacheRef are the release job's own inputs. BuildArgs
// are validation's.
type ImageBuild struct {
	Image, Context, File, Target, Platforms, CacheRef string
	BuildArgs                                         []string
}

// copiedImageInputs are the release job's inputs that decide what is built
// and which cache the build reads. The rest say where an image goes and how it
// is labeled, and a build that pushes nothing has no use for them.
var copiedImageInputs = []string{"image", "context", "file", "target", "platforms", "cache-ref"}

// unreachableImageInputs are inputs whose build needs what a pull request's
// run lacks: an artifact an earlier job uploaded, or a secret. Such an image
// keeps a build of its own.
var unreachableImageInputs = []string{"context-artifact", "openbao-build-secrets", "github-token-secret"}

// expressionRE finds each expression in a with: value. callerExpression is
// one that validate.yml can fill where it calls the shared workflow, because
// it reads only the github or vars context. needs, matrix and inputs name the
// release's own jobs and values.
var (
	expressionRE     = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
	callerExpression = regexp.MustCompile(`^\s*(github|vars)\.[A-Za-z0-9_.-]+\s*$`)
)

// ReleaseImageBuilds reads each entry's release job and returns the images it
// builds, in order. Each entry it cannot read becomes a problem, as the line
// the ci die reports, and its image is left out.
func ReleaseImageBuilds(root string, builds []config.ImageBuild) ([]ImageBuild, []string) {
	var (
		images   []ImageBuild
		problems []string
		parsed   = map[string]releaseWorkflow{}
	)
	for i, build := range builds {
		if build.Job == "" {
			problems = append(problems, fmt.Sprintf("image_builds entry %d has no job; expected the release job that builds its image", i+1))
			continue
		}
		name := build.Workflow
		if name == "" {
			name = defaultReleaseWorkflow
		}
		rel := path.Join(".github/workflows", name)
		workflow, seen := parsed[rel]
		if !seen {
			workflow = readReleaseWorkflow(root, rel)
			parsed[rel] = workflow
		}
		if workflow.problem != "" {
			problems = append(problems, workflow.problem)
			continue
		}
		image, problem := imageOfJob(rel, build, workflow.jobs)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		images = append(images, image)
	}
	return images, problems
}

// releaseJob is the part of a release job that names an image build.
type releaseJob struct {
	Uses string               `yaml:"uses"`
	With map[string]yaml.Node `yaml:"with"`
}

// releaseWorkflow is a release workflow's jobs, or the problem that kept them
// from being read.
type releaseWorkflow struct {
	jobs    map[string]releaseJob
	problem string
}

func readReleaseWorkflow(root, rel string) releaseWorkflow {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return releaseWorkflow{problem: "missing image_builds workflow: " + rel}
	}
	var doc struct {
		Jobs map[string]releaseJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return releaseWorkflow{problem: fmt.Sprintf("%s has YAML that does not parse (%s); expected a workflow", rel, err)}
	}
	return releaseWorkflow{jobs: doc.Jobs}
}

func imageOfJob(rel string, build config.ImageBuild, jobs map[string]releaseJob) (ImageBuild, string) {
	item := rel + " job " + build.Job
	job, ok := jobs[build.Job]
	if !ok {
		return ImageBuild{}, "missing image_builds job: " + item
	}
	if job.Uses != ImageBuildWorkflow {
		return ImageBuild{}, fmt.Sprintf("%s has uses: %q; expected uses: %s", item, job.Uses, ImageBuildWorkflow)
	}
	for _, input := range unreachableImageInputs {
		if _, set := job.With[input]; set {
			return ImageBuild{}, fmt.Sprintf("%s has with.%s; expected none of %s, which a pull request's run cannot fill", item, input, strings.Join(unreachableImageInputs, ", "))
		}
	}
	values := map[string]string{}
	for _, input := range copiedImageInputs {
		node, set := job.With[input]
		if !set {
			continue
		}
		if node.Kind != yaml.ScalarNode {
			return ImageBuild{}, fmt.Sprintf("%s has a with.%s that is not a string; expected a string", item, input)
		}
		for _, match := range expressionRE.FindAllStringSubmatch(node.Value, -1) {
			if !callerExpression.MatchString(match[1]) {
				return ImageBuild{}, fmt.Sprintf("%s has with.%s %s; expected a value whose expressions read only the github and vars contexts", item, input, node.Value)
			}
		}
		values[input] = strings.TrimSpace(node.Value)
	}
	if values["image"] == "" {
		return ImageBuild{}, "missing with.image: " + item
	}
	return ImageBuild{
		Image: values["image"], Context: values["context"], File: values["file"], Target: values["target"],
		Platforms: values["platforms"], CacheRef: values["cache-ref"], BuildArgs: build.BuildArgs,
	}, ""
}
