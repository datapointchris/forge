package cmd

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/datapointchris/goclikit"

	"github.com/datapointchris/forge/dies"
)

// A caller iterates the search result, so no match has to be an empty list, and
// a match carries the die's run count.
func TestDiesSearchJSONIsAlwaysAList(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() { diesSearchJSON = false })
	statsPath, err := dies.StatsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := dies.RecordRun(statsPath, dies.RunRecord{Die: "precommit", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	for query, wantRuns := range map[string][]int{"no-such-die": {}, "precommit": {1}} {
		var found []dieJSON
		if err := json.Unmarshal([]byte(runForge(t, "dies", "search", query, "--json")), &found); err != nil {
			t.Fatalf("dies search %s --json is not a list of dies: %v", query, err)
		}
		runs := make([]int, 0, len(found))
		for _, die := range found {
			runs = append(runs, die.Runs)
		}
		if found == nil || !slices.Equal(runs, wantRuns) {
			t.Errorf("dies search %s --json found %+v, want run counts %v", query, found, wantRuns)
		}
	}
}

// A die name in `dies stats` is refused when it names no die and no recorded
// run, and accepted when it names either, so a renamed die's history stays
// reachable under the name it ran as.
func TestDiesStatsRefusesANameThatMatchesNothing(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	statsPath, err := dies.StatsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := dies.RecordRun(statsPath, dies.RunRecord{Die: "renamed-die", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	if err := runLine(t, "dies", "stats", "no-such-die"); !errors.Is(err, goclikit.ErrUsage) {
		t.Errorf("dies stats no-such-die = %v, want a usage error", err)
	}
	for _, name := range []string{"precommit", "renamed-die"} {
		if err := runLine(t, "dies", "stats", name); err != nil {
			t.Errorf("dies stats %s = %v, want it accepted", name, err)
		}
	}
}
