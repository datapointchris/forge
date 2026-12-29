package dies

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/datapointchris/forge/ci"
	"github.com/datapointchris/forge/precommit"
	"github.com/datapointchris/forge/reconcile"
	"github.com/datapointchris/forge/toolchain"
)

// stampMark is toolchain.StampPrefix as a message names it. The stamp marks a
// file as generated, so its absence on an existing file makes that file
// hand-written by definition, and overwriting one would discard work with no
// way back.
var stampMark = strings.TrimSpace(toolchain.StampPrefix)

// managedMark marks a file forge deploys whole from a static template.
//
// Separate from the stamp because the two answer different questions. A
// generated file's content is derived from the manifest, so its marker carries
// the version and a staged rollout reads it. A tool config is a template copied
// verbatim, so ownership is the only fact its marker has to carry — a version
// there would make every manifest bump report eight files per repo as drift
// that no content change had touched.
const managedMark = "# forge-managed"

// managedMarkJSON5 is managedMark in a JSON5 file, whose comments open on //.
// .swift-format is one, and swift-format refuses a # line there.
const managedMarkJSON5 = "// forge-managed"

// forgeMarks are the first lines that identify a file as forge's own.
var forgeMarks = []string{toolchain.StampPrefix, managedMark, managedMarkJSON5}

// StampedFile is a file a die generates with the toolchain stamp on its first
// line, and the die that writes it.
type StampedFile struct {
	Path string `json:"path"`
	Die  string `json:"die"`
}

// StampedFiles names every file a die writes the stamp into, relative to a
// repo. A reader of the stamp takes this list from `forge stamp spec`, so one
// left off here is a file whose rollout nothing reports.
func StampedFiles() []StampedFile {
	return []StampedFile{
		{Path: precommit.ConfigPath, Die: PreCommit{}.Name()},
		{Path: ci.WorkflowPath, Die: CI{}.Name()},
		{Path: ci.ActionlintConfigPath, Die: CI{}.Name()},
		{Path: ci.SharedValidatePath, Die: SharedValidate{}.Name()},
	}
}

// generatedFile is one file the standard owns whole, as opposed to the
// append-only .gitignore the gitignore die asserts entries in.
type generatedFile struct {
	// rel is the repo-relative path.
	rel string
	// want is what the standard says it should contain.
	want string
	// have is what is there now, empty when the file does not exist.
	have string
	// exists distinguishes an absent file from an empty one.
	exists bool
	// supersededBy is the path whose config replaces this one, for a spelling
	// that comes out because the same settings land there.
	supersededBy string
	// executable writes the file 0755, for a script a hook runs by path.
	executable bool
}

func (f generatedFile) matches() bool { return f.exists && f.have == f.want }

// managed reports whether the die has anything to say about this path at all. A
// zero generatedFile names no path, which is how a die says the file is not its
// business in this repo.
func (f generatedFile) managed() bool { return f.rel != "" }

// wanted reports whether the standard says content belongs at this path.
//
// Separate from managed because a die has to distinguish three states, not two:
// the path is none of my business, the standard wants this content there, and
// the standard has withdrawn a file it once wrote. Collapsing the first and
// third lets a repo keep a generated file after it stops qualifying for one,
// with every verb reporting converged because nothing looks.
func (f generatedFile) wanted() bool { return f.rel != "" && f.want != "" }

// retracting reports whether a file the standard does not want is still on
// disk. The caller decides whether forge may remove it — a file without the
// stamp is not forge's to delete.
func (f generatedFile) retracting() bool { return f.rel != "" && f.want == "" && f.exists }

// change renders the file's state as the Change a plan shows. The patch beneath
// it carries the difference, so the line says only which file and in what way.
func (f generatedFile) change() (reconcile.Change, bool) {
	if !f.managed() || f.matches() {
		return reconcile.Change{}, false
	}

	// A retraction is Stale rather than Undeclared: forge wrote this file, and
	// Undeclared is reserved for what it did not put there and may not touch.
	if f.retracting() {
		detail := f.rel + " is not part of the standard; expected it removed"
		if f.supersededBy != "" {
			detail = fmt.Sprintf("%s holds the same settings as %s; expected only %s", f.rel, f.supersededBy, f.supersededBy)
		}
		return reconcile.Change{
			Item:    f.rel,
			Verdict: reconcile.Stale,
			Repair:  reconcile.Automatic,
			Detail:  detail,
			Patch:   unifiedDiff(f.rel, f.have, ""),
		}, true
	}
	if !f.wanted() {
		return reconcile.Change{}, false
	}

	verdict, detail := reconcile.Stale, f.rel+" differs from what forge generates"
	if !f.exists {
		verdict, detail = reconcile.Missing, "missing file: "+f.rel
	}

	return reconcile.Change{
		Item:    f.rel,
		Verdict: verdict,
		Repair:  reconcile.Automatic,
		Detail:  detail,
		Patch:   unifiedDiff(f.rel, f.have, f.want),
	}, true
}

func readGenerated(root, rel, want string) generatedFile {
	file := generatedFile{rel: rel, want: want}
	if data, err := os.ReadFile(filepath.Join(root, rel)); err == nil {
		file.exists = true
		file.have = string(data)
	}
	return file
}

// writeGenerated writes a generated file, creating its directory.
func writeGenerated(root string, file generatedFile) error {
	path := filepath.Join(root, file.rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if !file.executable {
		return os.WriteFile(path, []byte(file.want), 0o644)
	}
	// WriteFile keeps the mode of a file that exists, so the chmod follows it.
	if err := os.WriteFile(path, []byte(file.want), 0o755); err != nil {
		return err
	}
	return os.Chmod(path, 0o755)
}

// removeGenerated deletes a file the standard has withdrawn.
//
// The caller has already established that the file carries the stamp, which is
// the record proving forge wrote it. Without that record this would be forge
// deleting a repo's own file, which no verdict authorizes.
func removeGenerated(root string, file generatedFile) error {
	if err := os.Remove(filepath.Join(root, file.rel)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// handWritten reports whether a file exists carrying none of forge's markers,
// which is the one state the generators must never overwrite.
//
// The marker is the first line, or the second in a script, whose first line
// has to be its interpreter.
//
// An absent file is not hand-written. First deployment writes it, and a repo
// forge has never touched is reached only by a declaration.
func handWritten(root, rel string) bool {
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		return false
	}
	body := string(data)
	if strings.HasPrefix(body, "#!") {
		_, body, _ = strings.Cut(body, "\n")
	}
	for _, mark := range forgeMarks {
		if strings.HasPrefix(body, mark) {
			return false
		}
	}
	return true
}

// blocker is a finding that stops a sync landing and that apply cannot clear.
// `forge repos check` before a manifest bump is the gate that reads them.
func blocker(item, detail string) reconcile.Change {
	return reconcile.Change{
		Item:    item,
		Verdict: reconcile.Undeclared,
		Repair:  reconcile.ByHand,
		Detail:  detail,
	}
}

// blockerWithFix is a blocker whose fix is exact enough to print beneath it.
func blockerWithFix(item, detail, advice string) reconcile.Change {
	c := blocker(item, detail)
	c.Advice = advice
	return c
}

// unexpandedPlaceholder finds a generator placeholder that survived rendering.
//
// `${{ ... }}` is ordinary GitHub Actions syntax and must not read as a failed
// substitution, so only a `{{` not preceded by `$` counts.
func unexpandedPlaceholder(text string) bool {
	for i := range len(text) - 1 {
		if text[i] == '{' && text[i+1] == '{' && (i == 0 || text[i-1] != '$') {
			return true
		}
	}
	return false
}

// runValidator runs a tool inside a directory and returns its whole complaint,
// trimmed, or "" when it accepts what it read. Each caller picks the line a
// person reads, because each tool puts its reason in a different place.
//
// The error means that the tool gave no verdict: it did not start, or it was
// stopped before it finished. Neither says anything about the content.
//
// The working directory is set rather than passed as a flag. jactionlint has no
// -chdir, which the first real run found: every repo reported "flag provided
// but not defined" as a problem with its own workflow.
func runValidator(ctx context.Context, dir, tool string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runProcess(ctx, dir, nil, &out, &out, tool, args...)
	if err == nil {
		return "", nil
	}
	// ExitCode is -1 for a process that a signal ended.
	var exit *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() < 0 {
		return "", fmt.Errorf("%s did not finish: %w", tool, err)
	}
	if complaint := strings.TrimSpace(out.String()); complaint != "" {
		return complaint, nil
	}
	return err.Error(), nil
}

// notValidated is the Change for content that no validator judged. A box
// without the validator can still reconcile a repo, so it is Unknown rather
// than a blocker. Item describes the content and is never the path of a file,
// because a finding at a file's path holds back that file's write.
func notValidated(item string, cause error) reconcile.Change {
	return unknownChange(item, cause.Error())
}

// validations holds each validator answer already given in this process, keyed
// by the validator binary and the content it was handed.
var validations sync.Map

// memoValidation returns validate's answer for content, running validate only
// the first time this process asks tool about that content.
//
// A validator's answer depends on the binary and the content alone. Every
// Perform re-observes its repo before writing, so without this an apply runs
// the same validation again for each change it makes. The repo's files are
// still read live; only the answer about the generated content is reused.
//
// The binary's resolved path is part of the key, so a PATH that names another
// build gets its own answer. An error is no answer, whether the tool is absent
// or validate could not run it, so it is returned and never stored.
func memoValidation(tool, content string, validate func() (string, error)) (string, error) {
	bin, err := exec.LookPath(tool)
	if err != nil {
		return "", unmeasurable{tool + " is not installed"}
	}
	key := bin + "\x00" + content
	if answer, ok := validations.Load(key); ok {
		return answer.(string), nil
	}
	answer, err := validate()
	if err != nil {
		return "", err
	}
	validations.Store(key, answer)
	return answer, nil
}

// subFS narrows an embedded tree, passing a root of "." straight through.
func subFS(fsys fs.FS, dir string) (fs.FS, error) {
	if dir == "." || dir == "" {
		return fsys, nil
	}
	return fs.Sub(fsys, dir)
}
