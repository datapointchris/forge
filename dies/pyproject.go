package dies

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/datapointchris/forge/config"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// Pyproject merges the standard [tool.*] sections into a Python repo's
// pyproject.toml.
//
// Split from the pre-commit die on purpose, and it stays split. Adopting one
// better ruff setting through the full sync means also fanning out whatever the
// declaration currently pins, to every Python repo at once — coupling the cheap
// change to the expensive one is what stops it being made.
//
// The merge itself stays Python. tomlkit is the only thing in either ecosystem
// that edits TOML losslessly, and rewriting a repo's pyproject through a
// round-trip that drops its comments and key order is not a merge, it is a
// replacement. So this die is a Go shell around the script, which is the one
// place asset extraction survives the move off bash.
//
// The standard owns exactly the keys it writes, recorded as [tool.forge]
// managed. That record is what makes retraction possible: a key dropped from
// the template is removed everywhere on the next apply, because the record
// proves forge put it there — and a key absent from the record is the
// project's and is unreachable from the delete path.
//
// The record gates adoption too. A key the project already sets, to a value the
// standard disagrees with and the record does not claim, is reported as a
// conflict and left alone. It comes back ByHand, so check surfaces it and apply
// cannot reach it — only a person can say whether the project or the standard
// is right, and the prose around the key usually argues for the project.
//
// The die also holds each tool in devPinnedTools at the release its pre-commit
// hook pins, in every dependency group and extra naming it. That is the version
// `uv run ruff` resolves locally, and CI and the hook run the hook's, so the two
// would otherwise disagree about a finding. A write is followed by a lock
// wherever the repo keeps a uv.lock, so the lock never lags the spec it records.
type Pyproject struct{}

// devPinnedTools are the tools a repo's development dependencies hold at the
// release their pre-commit hook pins.
var devPinnedTools = []string{"ruff"}

func (Pyproject) Name() string { return "pyproject" }

func (Pyproject) Description() string {
	return "Merge the standard [tool.*] sections into a Python repo's pyproject.toml, losslessly. Owns only the keys it records, and retracts them when the template drops one."
}

func (Pyproject) Tags() []string {
	return []string{"python", "pyproject", "standardization", "golden-path"}
}

// pyprojectConflict is one key the project sets, the standard disagrees with,
// and the record does not claim. Only a person can settle which value wins.
type pyprojectConflict struct {
	Key      string `json:"key"`
	Project  string `json:"project"`
	Standard string `json:"standard"`
}

// mergeReport is the one JSON object merge_pyproject_tools.py prints.
type mergeReport struct {
	Status    string              `json:"status"`
	Conflicts []pyprojectConflict `json:"conflicts"`
	Retracted []string            `json:"retracted"`
	Patch     string              `json:"patch"`
}

// mergeStatuses is every status the script prints, for the refusal to name.
var mergeStatuses = []string{"current", "updated", "would-update"}

type pyprojectState struct {
	applicable bool
	reason     string
	patch      string
	drifted    bool
	conflicts  []pyprojectConflict
}

func (s pyprojectState) Summary() string {
	if !s.applicable {
		return s.reason
	}
	if len(s.conflicts) > 0 {
		return fmt.Sprintf("pyproject current, %s the standard disagrees with", reconcile.Plural(len(s.conflicts), "key", "keys"))
	}
	return "pyproject current"
}

// decodeMergeReport reads the script's one JSON object.
//
// Anything it cannot read is an error rather than a part to skip: a field it
// does not know, a field it needs left out, a status outside the three the
// script prints, or bytes after the object. Skipping one would leave the die
// reporting the key converged, which turns "I could not read this" into "I
// measured this and it was fine". Each refusal quotes what the script printed,
// because the likeliest cause is a line the script was never meant to print.
func decodeMergeReport(out string) (mergeReport, error) {
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	var report mergeReport
	if err := dec.Decode(&report); err != nil {
		opening, _, _ := strings.Cut(out, "\n")
		return mergeReport{}, fmt.Errorf("merge printed %q, want one JSON object of status, conflicts, retracted and patch: %w", opening, err)
	}
	if rest := strings.TrimSpace(out[dec.InputOffset():]); rest != "" {
		return mergeReport{}, fmt.Errorf("merge printed %q after its report, want nothing", rest)
	}
	// An absent or null list decodes as an empty one, and an empty conflicts
	// list is the converged reading. The script writes both lists on every run.
	if report.Conflicts == nil || report.Retracted == nil {
		return mergeReport{}, fmt.Errorf("merge printed a report without its conflicts or retracted list, want both, empty where there are none")
	}
	if !slices.Contains(mergeStatuses, report.Status) {
		return mergeReport{}, fmt.Errorf("merge reported status %q, want one of %s", report.Status, strings.Join(mergeStatuses, ", "))
	}
	return report, nil
}

func (Pyproject) Observe(ctx context.Context, t reconcile.Target) (reconcile.Observation, error) {
	if !slices.Contains(t.Repo.Toolchain.Stacks(), config.StackPython) {
		return pyprojectState{reason: "declares no python component"}, nil
	}
	if _, err := os.Stat(t.Path("pyproject.toml")); os.IsNotExist(err) {
		return pyprojectState{reason: "no pyproject.toml"}, nil
	} else if err != nil {
		return nil, err
	}
	if _, err := os.Stat(t.Path("uv.lock")); err == nil {
		if _, err := pinnedUV(t.Assets.Manifest); err != nil {
			return nil, err
		}
	}

	// --check is the read. The script reports what it would write, with the
	// unified diff as the patch, and writes nothing.
	out, err := runMergeScript(ctx, t, "--check")
	if err != nil {
		return nil, err
	}

	report, err := decodeMergeReport(out)
	if err != nil {
		return nil, err
	}
	switch report.Status {
	case "current":
		return pyprojectState{applicable: true, conflicts: report.Conflicts}, nil
	case "would-update":
		return pyprojectState{applicable: true, drifted: true, patch: report.Patch, conflicts: report.Conflicts}, nil
	default:
		return nil, fmt.Errorf("merge reported %q to a --check, want current or would-update", report.Status)
	}
}

func (Pyproject) Diff(_ reconcile.Target, observed reconcile.Observation) ([]reconcile.Change, error) {
	state, ok := observed.(pyprojectState)
	if !ok {
		return nil, fmt.Errorf("pyproject: unexpected observation %T", observed)
	}
	var changes []reconcile.Change
	if state.drifted {
		changes = append(changes, reconcile.Change{
			Item:    "pyproject.toml",
			Verdict: reconcile.Stale,
			Repair:  reconcile.Automatic,
			Detail:  "pyproject.toml's [tool.*] sections differ from the standard",
			// The diff travels with the change so a plan across every Python repo
			// shows the template edit as it will land, which is the whole reason
			// this die was split out.
			Patch: state.patch,
		})
	}

	// ByHand, so apply cannot reach it and check is where it surfaces. Adopting
	// the standard here would overwrite a value the project chose, and the
	// comment explaining that value would survive to contradict the new one.
	for _, c := range state.conflicts {
		changes = append(changes, reconcile.Change{
			Item:     "pyproject.toml " + c.Key,
			Verdict:  reconcile.Stale,
			Repair:   reconcile.ByHand,
			Detail:   fmt.Sprintf("pyproject.toml sets %s to %s; expected %s", c.Key, c.Project, c.Standard),
			Observed: c.Project,
		})
	}
	return changes, nil
}

func (p Pyproject) Perform(ctx context.Context, t reconcile.Target, change reconcile.Change) (reconcile.Outcome, error) {
	out, err := runMergeScript(ctx, t)
	if err != nil {
		return reconcile.Outcome{Change: change, Status: reconcile.Failed, Message: err.Error()}, nil
	}

	report, err := decodeMergeReport(out)
	if err != nil {
		return reconcile.Outcome{Change: change, Status: reconcile.Failed, Message: err.Error()}, nil
	}
	switch report.Status {
	case "current":
		return reconcile.Outcome{Change: change, Status: reconcile.Skipped, Message: "already current"}, nil
	case "updated":
		if _, err := os.Stat(t.Path("uv.lock")); err == nil {
			if err := lockWithPinnedUV(ctx, t); err != nil {
				return reconcile.Outcome{Change: change, Status: reconcile.Failed, Message: "merged, then uv lock failed: " + err.Error()}, nil
			}
		}
		// Neither a retraction nor a conflict is ever silent. The first names
		// what was removed; the second names a key this run deliberately left
		// alone, which would otherwise read as merged.
		notes := make([]string, 0, len(report.Retracted)+len(report.Conflicts))
		for _, key := range report.Retracted {
			notes = append(notes, "retracted "+key)
		}
		for _, c := range report.Conflicts {
			notes = append(notes, "left "+c.Key+" at "+c.Project)
		}
		message := "merged"
		if len(notes) > 0 {
			message = "merged — " + strings.Join(notes, "; ")
		}
		return reconcile.Outcome{Change: change, Status: reconcile.Done, Message: message}, nil
	default:
		return reconcile.Outcome{Change: change, Status: reconcile.Failed, Message: fmt.Sprintf("merge reported %q to a write, want current or updated", report.Status)}, nil
	}
}

// runMergeScript runs the merge script in the environment its lock fixes.
//
// `--script` keeps uv from building the repo being edited just to run the
// script. `--locked` refuses a lock that the script's header has moved past, and
// uv checks each download against the lock's hash.
func runMergeScript(ctx context.Context, t reconcile.Target, extraArgs ...string) (string, error) {
	dir, err := mergeScriptDir(t.Assets.PreCommit)
	if err != nil {
		return "", err
	}

	pins, err := devPins(t.Assets.Manifest)
	if err != nil {
		return "", err
	}

	args := append([]string{"run", "--locked", "--script", filepath.Join(dir, "merge_pyproject_tools.py")}, extraArgs...)
	args = append(args, pins...)
	args = append(args, filepath.Join(dir, "pyproject-tools.toml"), "pyproject.toml")
	return runIn(ctx, t.Repo.Path, "uv", args...)
}

// lockWithPinnedUV re-locks with the release the uv-lock hook pins. A lock whose
// content changes takes the format revision of the uv that wrote it, so the uv
// on PATH would leave a revision the hook rewrites on its next change.
func lockWithPinnedUV(ctx context.Context, t reconcile.Target) error {
	version, err := pinnedUV(t.Assets.Manifest)
	if err != nil {
		return err
	}
	_, err = runIn(ctx, t.Repo.Path, "uvx", "uv@"+version, "lock")
	return err
}

// pinnedUV is the release the uv-pre-commit hook pins. Observe asks for it
// before the merge writes, so a declaration without one refuses a locked repo
// instead of merging its pyproject.toml and leaving uv.lock behind the new spec.
func pinnedUV(manifest *toolchain.Toolchain) (string, error) {
	if manifest != nil {
		if version, pinned := manifest.HookPinnedVersion("uv"); pinned {
			return version, nil
		}
	}
	return "", fmt.Errorf("pyproject: the toolchain declaration pins no pre-commit hook for uv, so uv.lock could not be re-locked")
}

// devPins renders devPinnedTools as the script's `--pin NAME==VERSION`
// arguments. A tool the declaration cannot pin is a refusal rather than a
// dependency left floating, the same answer an unfilled block pin gets.
func devPins(manifest *toolchain.Toolchain) ([]string, error) {
	if manifest == nil {
		return nil, fmt.Errorf("pyproject: no toolchain declaration to pin %s from", strings.Join(devPinnedTools, ", "))
	}
	var args []string
	for _, tool := range devPinnedTools {
		version, pinned := manifest.HookPinnedVersion(tool)
		if !pinned {
			return nil, fmt.Errorf("pyproject: the toolchain declaration pins no pre-commit hook for %s", tool)
		}
		args = append(args, "--pin", tool+"=="+version)
	}
	return args, nil
}

// mergeAssets are the embedded files that one merge run reads.
var mergeAssets = []string{
	"scripts/merge_pyproject_tools.py",
	"scripts/merge_pyproject_tools.py.lock",
	"configs/pyproject-tools.toml",
}

// mergeScriptDir extracts mergeAssets into a directory under forge's cache,
// named by a hash of what they hold. Extraction survives here and nowhere else.
//
// uv keeps one environment for each script path, so a script run from a
// temporary directory leaves an environment in uv's cache every time. The walk
// measures several repos at once, so the files land in a staging directory that
// is renamed into place whole.
func mergeScriptDir(fsys fs.FS) (string, error) {
	contents := make(map[string][]byte, len(mergeAssets))
	sum := sha256.New()
	for _, name := range mergeAssets {
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return "", fmt.Errorf("reading embedded %s: %w", name, err)
		}
		contents[filepath.Base(name)] = data
		_, _ = fmt.Fprintf(sum, "%s %d\n%s", name, len(data), data)
	}

	parent := filepath.Join(config.CacheHome(), "pyproject-merge")
	dir := filepath.Join(parent, hex.EncodeToString(sum.Sum(nil))[:16])
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(parent, "staging-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	for name, data := range contents {
		if err := os.WriteFile(filepath.Join(staging, name), data, 0o644); err != nil {
			return "", err
		}
	}
	if err := os.Rename(staging, dir); err != nil {
		// Another repo's measurement put the same files there first.
		if _, statErr := os.Stat(dir); statErr == nil {
			return dir, nil
		}
		return "", err
	}
	return dir, nil
}
