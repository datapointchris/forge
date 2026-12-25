package ci

import (
	"os"
	"testing"
)

// Throwaway: fails on a runner so the cancel job can be watched. Never merged.
func TestFailsOnlyInActions(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatal("deliberate failure, to watch cancel-run-after-go end the run")
	}
}
