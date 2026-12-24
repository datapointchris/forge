package ci

import (
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DraftGuard is every job's `if:`, so a draft pull request's run starts no job.
// A draft's review round runs before its CI, and marking it ready starts the
// one run that tests it. Every other event, a call from a release included,
// runs every job.
const DraftGuard = "github.event_name != 'pull_request' || !github.event.pull_request.draft"

// ownPullRequestRun holds where this workflow runs for a pull request itself.
// Inside a called workflow every github value is the caller's, workflow_ref
// included, so a release or another caller never matches.
const ownPullRequestRun = "github.event_name == 'pull_request' && contains(github.workflow_ref, '/" + WorkflowPath + "@')"

// concurrencyLines key a pull request's runs to its number, so a newer push
// cancels the run in progress. Only a push cancels. Marking a draft ready
// tests the same commit, so its run waits for the draft's run to end rather
// than cancel it. Any other run is keyed to its own run, so nothing cancels it.
// A caller's group differs, because GitHub cancels a called workflow that
// shares its caller's group as a deadlock.
var concurrencyLines = []string{
	"# A newer push to a pull request cancels its run in progress. A run another",
	"# workflow calls, such as a release, is keyed to its own run, so nothing",
	"# cancels it.",
	"concurrency:",
	"  group: validate-${{ " + ownPullRequestRun + " && github.event.pull_request.number || github.run_id }}",
	"  cancel-in-progress: ${{ " + ownPullRequestRun + " && github.event.action == 'synchronize' }}",
}

// earlierDraftGuards holds each spelling of DraftGuard that forge wrote before
// the current one. A custom job keeps the guard forge wrote into it, so a
// changed DraftGuard would otherwise stack on the old one. Add the old text
// here whenever DraftGuard changes.
var earlierDraftGuards []string

// guardCustomJobs gives each job in an after:all section the draft guard. A
// job with no `if:` gains DraftGuard, and a one-line `if:` becomes the guard
// joined to the job's own condition. A guard forge wrote before is replaced, and
// a job already holding the current one is left alone, so a regeneration
// settles. A multi-line `if:`, or a section that does not parse as jobs, is
// returned as written.
func guardCustomJobs(section string) string {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(section), &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return section
	}
	lines := strings.Split(section, "\n")
	type edit struct {
		line    int
		replace bool
		text    string
	}
	var edits []edit
	jobs := doc.Content[0]
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		key, job := jobs.Content[i], jobs.Content[i+1]
		if job.Kind != yaml.MappingNode || len(job.Content) == 0 {
			continue
		}
		indent := strings.Repeat(" ", job.Content[0].Column-1)
		ifKey, condition := mappingEntry(job, "if")
		switch {
		case condition == nil:
			edits = append(edits, edit{line: key.Line, text: indent + "if: " + DraftGuard})
		case condition.Line == ifKey.Line && condition.Style&(yaml.LiteralStyle|yaml.FoldedStyle) == 0:
			text := indent + "if: " + DraftGuard
			if own := ownCondition(condition.Value); own != "" {
				text = indent + "if: ${{ (" + DraftGuard + ") && (" + own + ") }}"
			}
			if condition.LineComment != "" {
				text += " " + condition.LineComment
			}
			if text != lines[ifKey.Line-1] {
				edits = append(edits, edit{line: ifKey.Line, replace: true, text: text})
			}
		}
	}
	slices.SortFunc(edits, func(a, b edit) int { return b.line - a.line })
	for _, each := range edits {
		if each.replace {
			lines[each.line-1] = each.text
			continue
		}
		lines = slices.Insert(lines, each.line, each.text)
	}
	return strings.Join(lines, "\n")
}

// ownCondition is a custom job's `if:` without the draft guard that forge
// wrote into it, in the current spelling or an earlier one.
func ownCondition(value string) string {
	bare := bareExpression(value)
	for _, guard := range append([]string{DraftGuard}, earlierDraftGuards...) {
		if bare == guard {
			return ""
		}
		if rest, ok := strings.CutPrefix(bare, "("+guard+") && ("); ok && strings.HasSuffix(rest, ")") {
			return strings.TrimSuffix(rest, ")")
		}
	}
	return bare
}

// bareExpression is an `if:` value without the ${{ }} around it.
func bareExpression(value string) string {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "${{") && strings.HasSuffix(trimmed, "}}") {
		return strings.TrimSpace(trimmed[3 : len(trimmed)-2])
	}
	return trimmed
}
