package dies

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/goclikit/timewindow"
)

// StatsPath is the run log under forge's state directory, which `dies stats`
// reads and every check, plan and apply appends to.
//
// A log kept under forge's data directory holds history found nowhere else,
// so where the state directory has no log yet, that one is moved into place.
func StatsPath() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, statsFile)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return path, nil
	}
	dataDir, err := config.DataDir()
	if err != nil {
		return path, nil
	}
	misplaced := filepath.Join(dataDir, statsFile)
	if _, err := os.Stat(misplaced); err != nil {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("creating state directory: %w", err)
	}
	if err := os.Rename(misplaced, path); err != nil {
		return "", fmt.Errorf("moving the run log from %s to %s: %w", misplaced, path, err)
	}
	return path, nil
}

const statsFile = "stats.jsonl"

type RunRecord struct {
	Die       string            `json:"die"`
	Timestamp time.Time         `json:"timestamp"`
	Results   map[string]string `json:"results"`
	OK        int               `json:"ok"`
	Skip      int               `json:"skip"`
	Fail      int               `json:"fail"`
}

func RecordRun(statsPath string, record RunRecord) error {
	dir := filepath.Dir(statsPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating stats directory: %w", err)
	}

	f, err := os.OpenFile(statsPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("opening stats file: %w", err)
	}
	defer func() { _ = f.Close() }()

	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshaling run record: %w", err)
	}

	if _, err := f.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("writing run record: %w", err)
	}

	return nil
}

// LoadStats reads every run in the log, and counts the lines it skipped
// because they would not parse. A caller reports that count, because totals
// built without those runs are short.
func LoadStats(statsPath string) (records []RunRecord, skipped int, err error) {
	skipped, err = eachRun(statsPath, func(line []byte) bool {
		var rec RunRecord
		if json.Unmarshal(line, &rec) != nil {
			return false
		}
		records = append(records, rec)
		return true
	})
	return records, skipped, err
}

// eachRun hands each line of the run log to read, in the order they were
// written. A log that does not exist has no lines. A run cut short can leave
// half a line, so read reports whether a line parsed, and eachRun returns the
// count of lines that did not. One such line never stops the read.
func eachRun(statsPath string, read func(line []byte) bool) (skipped int, err error) {
	f, err := os.Open(statsPath)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("opening stats file: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if line := scanner.Bytes(); len(line) > 0 && !read(line) {
			skipped++
		}
	}
	if err := scanner.Err(); err != nil {
		return skipped, fmt.Errorf("reading stats: %w", err)
	}
	return skipped, nil
}

func StatsForDie(records []RunRecord, name string) []RunRecord {
	var filtered []RunRecord
	for _, r := range records {
		if r.Die == name {
			filtered = append(filtered, r)
		}
	}
	return filtered
}

// Within returns the records inside the window, preserving order.
func Within(records []RunRecord, window timewindow.Window) []RunRecord {
	var kept []RunRecord
	for _, r := range records {
		if window.Contains(r.Timestamp) {
			kept = append(kept, r)
		}
	}
	return kept
}

// SortNewestFirst orders records most-recent-first, in place. The log is an
// append-only JSONL, so its natural order puts the oldest run on the reader's
// first screen — which is what trained skimming past the whole report.
func SortNewestFirst(records []RunRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		return records[i].Timestamp.After(records[j].Timestamp)
	})
}

// DieStats totals one die's runs over whatever window it was built from.
type DieStats struct {
	Die     string    `json:"die"`
	Runs    int       `json:"runs"`
	LastRun time.Time `json:"last_run"`
	OK      int       `json:"ok"`
	Skip    int       `json:"skip"`
	Fail    int       `json:"fail"`
}

// AggregateByDie collapses runs to one row per die, most-recently-run first.
// Per-run rows grow without bound while the number of dies does not, so the
// aggregate is what stays readable as the log fills up.
func AggregateByDie(records []RunRecord) []DieStats {
	byDie := make(map[string]*DieStats)
	for _, r := range records {
		s, ok := byDie[r.Die]
		if !ok {
			s = &DieStats{Die: r.Die}
			byDie[r.Die] = s
		}
		s.Runs++
		s.OK += r.OK
		s.Skip += r.Skip
		s.Fail += r.Fail
		if r.Timestamp.After(s.LastRun) {
			s.LastRun = r.Timestamp
		}
	}

	aggregated := make([]DieStats, 0, len(byDie))
	for _, s := range byDie {
		aggregated = append(aggregated, *s)
	}
	sort.Slice(aggregated, func(i, j int) bool {
		if aggregated[i].LastRun.Equal(aggregated[j].LastRun) {
			return aggregated[i].Die < aggregated[j].Die
		}
		return aggregated[i].LastRun.After(aggregated[j].LastRun)
	})
	return aggregated
}

type DieSummary struct {
	RunCount int
	LastRun  time.Time
}

// LoadSummaries counts each die's runs in the log and finds its last one.
//
// It decodes two fields of each line and keeps no record. A line also holds a
// result per repo, and the log gains a line per die on every run, so decoding
// all of it costs more than the count is worth. It also returns how many
// lines would not parse, as LoadStats does.
func LoadSummaries(statsPath string) (map[string]DieSummary, int, error) {
	summaries := make(map[string]DieSummary)
	skipped, err := eachRun(statsPath, func(line []byte) bool {
		var run struct {
			Die       string    `json:"die"`
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(line, &run) != nil {
			return false
		}
		s := summaries[run.Die]
		s.RunCount++
		if run.Timestamp.After(s.LastRun) {
			s.LastRun = run.Timestamp
		}
		summaries[run.Die] = s
		return true
	})
	if err != nil {
		return nil, skipped, err
	}
	return summaries, skipped, nil
}
