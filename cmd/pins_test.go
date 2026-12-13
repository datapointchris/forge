package cmd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/datapointchris/goclikit"

	"github.com/datapointchris/forge/gitenv"
	"github.com/datapointchris/forge/reconcile"
)

// The rollout that lands a person's yes reads these codes and nothing else, so
// a diff, a refusal and a typo each need their own.
func TestPinsExitsOneOnADiffThreeOnARefusalAndTwoOnAMisspelledPin(t *testing.T) {
	checkout := t.TempDir()
	for rel, body := range map[string]string{
		"go.mod":             "module example.com/app\n\ngo 1.26\n",
		"Dockerfile":         "FROM golang:1.26.1-alpine AS build\n",
		"docker-compose.yml": "services:\n  db:\n    image: postgres:16.4-alpine\n",
	} {
		if err := os.WriteFile(filepath.Join(checkout, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"add", "go.mod", "Dockerfile", "docker-compose.yml"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "-m", "init"},
	} {
		git := exec.CommandContext(t.Context(), "git", append([]string{"-C", checkout}, args...)...)
		git.Env = gitenv.WithoutRepoTarget(os.Environ())
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	registry := filepath.Join(t.TempDir(), "repos.json")
	body := `{"owner": "me", "repos": [{"name": "app", "path": "` + checkout + `", "status": "active", "owner": "me",
		"toolchain": {"components": [{"stack": "go", "dir": "."}]}}]}`
	if err := os.WriteFile(registry, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfgPath, pinsJSON = "", false })
	digest := "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for _, tc := range []struct {
		args []string
		code reconcile.ExitCode
	}{
		{[]string{"plan", "app", "image:postgres=16.9-alpine" + digest}, reconcile.ExitDrift},
		{[]string{"apply", "app", "image:golang=1.26.2-alpine" + digest}, reconcile.ExitIssue},
		// No site names nginx, and the missing digest is still a typo.
		{[]string{"plan", "app", "image:nginx=1.28"}, reconcile.ExitUsage},
		{[]string{"plan", "app", "postgres=16.9"}, reconcile.ExitUsage},
	} {
		err := runLine(t, append([]string{"pins", "-c", registry}, tc.args...)...)
		var verdict *reconcile.ExitError
		switch {
		case tc.code == reconcile.ExitUsage && !errors.Is(err, goclikit.ErrUsage):
			t.Errorf("pins %v = %v, want a usage error", tc.args, err)
		case tc.code != reconcile.ExitUsage && (!errors.As(err, &verdict) || verdict.Code != tc.code):
			t.Errorf("pins %v = %v, want exit %d", tc.args, err, tc.code)
		}
	}
}
