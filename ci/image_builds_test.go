package ci

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/datapointchris/forge/config"
)

// life's release.yml builds its API image at target production and its web
// image from web/. Its registry row names each job, so a change to either
// job's image, context, Dockerfile, target, platforms or cache reaches
// validation with no registry edit. Build arguments come from the row. A job
// whose build validation cannot repeat is refused by name: a call of another
// workflow, an artifact or a secret it needs, or a value read from an earlier
// job's output.
func TestLifesReleaseJobsGiveValidationTheirImagesWithNoRegistryCopy(t *testing.T) {
	root := t.TempDir()
	release := `name: Release
on: push
jobs:
  api-image:
    needs: version
    uses: ` + ImageBuildWorkflow + `
    with:
      image: ghcr.io/${{ github.repository_owner }}/life
      tags: type=raw,value=${{ needs.version.outputs.version }}
      runs-on: '["self-hosted", "release", "docker"]'
      push: true
      context: .
      file: Dockerfile
      target: production
      platforms: linux/amd64,linux/arm64
      cache-ref: ${{ vars.HOMELAB_REGISTRY }}/life:buildcache
      build-args: VERSION=${{ needs.version.outputs.version }}
  web-image:
    uses: ` + ImageBuildWorkflow + `
    with:
      image: ghcr.io/${{ github.repository_owner }}/life-web
      tags: latest
      runs-on: '["ubuntu-26.04"]'
      context: web
      file: web/Dockerfile
      build-args: |
        VITE_OTEL_INGEST_TOKEN=${{ vars.OTEL_INGEST_TOKEN }}
  artifact-image:
    uses: ` + ImageBuildWorkflow + `
    with:
      image: ghcr.io/owner/binary
      tags: latest
      runs-on: '["ubuntu-26.04"]'
      context-artifact: binaries
  versioned-image:
    uses: ` + ImageBuildWorkflow + `
    with:
      image: ghcr.io/owner/${{ needs.plan.outputs.name }}
      tags: latest
      runs-on: '["ubuntu-26.04"]'
  pinned-image:
    uses: datapointchris/reusable-workflows/.github/workflows/image-build.yml@v1.4.0
    with:
      image: ghcr.io/owner/pinned
`
	dir := filepath.Join(root, ".github", "workflows")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "release.yml"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}

	images, problems := ReleaseImageBuilds(root, []config.ImageBuild{
		{Job: "api-image", BuildArgs: []string{"VERSION=0.0.0"}},
		{Workflow: "release.yml", Job: "web-image"},
		{Job: "artifact-image"},
		{Job: "versioned-image"},
		{Job: "pinned-image"},
		{Job: "absent-image"},
		{Workflow: "publish.yml", Job: "image"},
		{},
	})
	want := []ImageBuild{
		{
			Image: "ghcr.io/${{ github.repository_owner }}/life", Context: ".", File: "Dockerfile", Target: "production",
			Platforms: "linux/amd64,linux/arm64", CacheRef: "${{ vars.HOMELAB_REGISTRY }}/life:buildcache",
			BuildArgs: []string{"VERSION=0.0.0"},
		},
		{Image: "ghcr.io/${{ github.repository_owner }}/life-web", Context: "web", File: "web/Dockerfile"},
	}
	if !reflect.DeepEqual(images, want) {
		t.Errorf("images = %#v\nwant %#v", images, want)
	}
	for i, fragment := range []string{
		"job artifact-image has with.context-artifact",
		"job versioned-image has with.image ghcr.io/owner/${{ needs.plan.outputs.name }}",
		`job pinned-image has uses: "datapointchris/reusable-workflows/.github/workflows/image-build.yml@v1.4.0"`,
		"missing image_builds job: .github/workflows/release.yml job absent-image",
		"missing image_builds workflow: .github/workflows/publish.yml",
		"image_builds entry 8 has no job",
	} {
		if i >= len(problems) || !strings.Contains(problems[i], fragment) {
			t.Errorf("problem %d is %q, want one naming %q; all: %q", i, at(problems, i), fragment, problems)
		}
	}
	if len(problems) != 6 {
		t.Errorf("%d problems, want 6: %q", len(problems), problems)
	}
}

func at(items []string, i int) string {
	if i < len(items) {
		return items[i]
	}
	return ""
}
