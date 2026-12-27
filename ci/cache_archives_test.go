package ci

import (
	"os"
	"strings"
	"testing"
)

// The warm job fills each cache by running what the job that reads it runs. A
// command copied there and then changed in its reader would fill a cache the
// reader never asks for, and every job would run cold with nothing failing.
func TestTheWarmJobRunsEachCommandAsTheJobThatReadsTheCacheWritesIt(t *testing.T) {
	blocksFS := os.DirFS("blocks")
	warm, err := loadBlock(blocksFS, WarmMainCachesJob)
	if err != nil {
		t.Fatal(err)
	}
	for command, reader := range map[string]string{
		"uv sync --all-extras --dev":                                                                "python",
		"go install golang.org/x/vuln/cmd/govulncheck@{{pin}}":                                      "go",
		`uvx --python {{pin}} --exclude-newer {{pin}} pre-commit@{{pin}} run "$hook" "${scope[@]}"`: "hooks",
		"export GOTOOLCHAIN=auto":                                                                   "hooks",
		"uses: actions/setup-node@{{pin}}":                                                          "hooks",
	} {
		block, err := loadBlock(blocksFS, reader)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(warm, command) {
			t.Errorf("the %s block no longer runs %q", WarmMainCachesJob, command)
		}
		if !strings.Contains(block, command) {
			t.Errorf("the %s block no longer runs %q, so the %s block fills a cache it does not read", reader, command, WarmMainCachesJob)
		}
	}
}
