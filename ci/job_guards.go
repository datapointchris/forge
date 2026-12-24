package ci

import (
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DraftGuard holds where a run is not a draft pull request's, so a draft's run
// starts no job. A draft's review round runs before its CI, and marking it
// ready starts the one run that tests it. Every other event, a call from a
// release included, runs every job.
const DraftGuard = "github.event_name != 'pull_request' || !github.event.pull_request.draft"

// AlreadyPassedJob names the job that answers whether a run of this workflow
// already passed the pushed commit's tree, and the block it is built from.
// Every other job needs it.
const AlreadyPassedJob = "already-passed"

// alreadyPassedRuns holds where AlreadyPassedJob runs. A release calls this
// workflow on a push. A pull request's run tests its own tree, so the job
// skips there.
const alreadyPassedRuns = "github.event_name == 'push'"

// notAlreadyPassed holds where AlreadyPassedJob found no passed run of this
// tree. Its output is empty where it skipped or failed, so every job runs.
const notAlreadyPassed = "needs." + AlreadyPassedJob + ".outputs.passed != 'true'"

// canceledCheck is GitHub's status function that holds once a run is
// canceled. always() would start a job in a canceled run.
const canceledCheck = "cancelled()" //nolint:misspell // GitHub's spelling of its own function, which an expression must name

// statusFunctionRE matches a status check function. GitHub prepends success()
// to a job's condition that names none.
var statusFunctionRE = regexp.MustCompile(`\b(?:success|failure|always|` + strings.TrimSuffix(canceledCheck, "()") + `)\s*\(`)

// jobGuard is the `if:` of a job that needs AlreadyPassedJob beside needs, its
// other needs, and joins own, the job's own condition.
//
// GitHub's implicit success() would skip the job wherever AlreadyPassedJob
// skipped, as on every pull request. So where own names no status function,
// the guard opens with the negated canceledCheck and requires each other
// need's success itself, as success() would. Where own names one, that
// function decides.
func jobGuard(needs []string, own string) string {
	terms := []string{"(" + DraftGuard + ")", notAlreadyPassed}
	if !statusFunctionRE.MatchString(own) {
		terms = append([]string{"!" + canceledCheck}, terms...)
		for _, need := range needs {
			terms = append(terms, "needs."+need+".result == 'success'")
		}
	}
	if own != "" {
		terms = append(terms, "("+own+")")
	}
	return "${{ " + strings.Join(terms, " && ") + " }}"
}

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

// earlierGuards holds each guard that forge wrote into a custom job before
// jobGuard, as `G` alone or as `(G) && (own)`. A custom job keeps the guard
// forge wrote into it, so a changed guard would otherwise stack on the old one.
// Add the old text here whenever a guard of that shape is replaced.
var earlierGuards = []string{DraftGuard}

// writtenGuardRE matches a condition that jobGuard wrote, capturing the job's
// own condition.
var writtenGuardRE = regexp.MustCompile(`^(?:` + regexp.QuoteMeta("!"+canceledCheck) + ` && )?\(` + regexp.QuoteMeta(DraftGuard) + `\) && ` +
	regexp.QuoteMeta(notAlreadyPassed) + `(?: && needs\.[A-Za-z0-9_-]+\.result == 'success')*(?: && \((.*)\))?$`)

// guardCustomJobs gives each job in an after:all section the guard every
// generated job carries, and AlreadyPassedJob among its needs. A one-line
// `if:` becomes the guard joined to the job's own condition. A guard forge
// wrote before is replaced, and a job already holding the current one is left
// alone, so a regeneration settles. A multi-line `if:`, a `needs:` in a shape
// other than a name or a list of names, or a section that does not parse as
// jobs, is returned as written.
func guardCustomJobs(section string) string {
	var doc yaml.Node
	if yaml.Unmarshal([]byte(section), &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return section
	}
	lines := strings.Split(section, "\n")
	var edits []lineEdit
	jobs := doc.Content[0]
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		key, job := jobs.Content[i], jobs.Content[i+1]
		if job.Kind != yaml.MappingNode || len(job.Content) == 0 {
			continue
		}
		indent := strings.Repeat(" ", job.Content[0].Column-1)
		ifKey, condition := mappingEntry(job, "if")
		if condition != nil && (condition.Line != ifKey.Line || condition.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0) {
			continue
		}
		needs, needsEdit, ok := alreadyPassedNeed(job, lines, indent)
		if !ok {
			continue
		}
		var own, comment, needsLine string
		if condition != nil {
			own = ownCondition(condition.Value)
			if condition.LineComment != "" {
				comment = " " + condition.LineComment
			}
		}
		if _, value := mappingEntry(job, "needs"); value == nil {
			needsLine = "\n" + indent + "needs: " + AlreadyPassedJob
		}
		text := indent + "if: " + jobGuard(needs, own) + comment
		switch {
		case condition == nil:
			edits = append(edits, lineEdit{line: key.Line, text: text + needsLine})
		case text != lines[ifKey.Line-1] || needsLine != "":
			edits = append(edits, lineEdit{line: ifKey.Line, replace: true, text: text + needsLine})
		}
		if needsEdit != nil {
			edits = append(edits, *needsEdit)
		}
	}
	slices.SortFunc(edits, func(a, b lineEdit) int { return b.line - a.line })
	for _, each := range edits {
		if each.replace {
			lines[each.line-1] = each.text
			continue
		}
		lines = slices.Insert(lines, each.line, each.text)
	}
	return strings.Join(lines, "\n")
}

// lineEdit replaces the 1-based line, or inserts text after it.
type lineEdit struct {
	line    int
	replace bool
	text    string
}

// alreadyPassedNeed reads a custom job's needs, without AlreadyPassedJob, and
// the edit that adds AlreadyPassedJob to a `needs:` that lacks it. A job with
// no `needs:` gets none here, because the guard's edit writes the line. ok is
// false for a shape that cannot take the name: anything but one name, a flow
// list on one line, or a block list of names.
func alreadyPassedNeed(job *yaml.Node, lines []string, indent string) (needs []string, edit *lineEdit, ok bool) {
	key, value := mappingEntry(job, "needs")
	if value == nil {
		return nil, nil, true
	}
	var items []*yaml.Node
	switch value.Kind {
	case yaml.ScalarNode:
		items = []*yaml.Node{value}
	case yaml.SequenceNode:
		items = value.Content
	default:
		return nil, nil, false
	}
	listed := false
	for _, item := range items {
		if item.Kind != yaml.ScalarNode {
			return nil, nil, false
		}
		if item.Value == AlreadyPassedJob {
			listed = true
			continue
		}
		needs = append(needs, item.Value)
	}
	if listed {
		return needs, nil, true
	}
	if value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0 {
		last := items[len(items)-1]
		return needs, &lineEdit{line: last.Line, text: strings.Repeat(" ", last.Column-3) + "- " + AlreadyPassedJob}, true
	}
	for _, item := range items {
		if item.Line != key.Line {
			return nil, nil, false
		}
	}
	text := indent + "needs: [" + strings.Join(append(slices.Clone(needs), AlreadyPassedJob), ", ") + "]"
	if comment := lineComment(lines[key.Line-1]); comment != "" {
		text += " " + comment
	}
	return needs, &lineEdit{line: key.Line, replace: true, text: text}, true
}

// lineComment is the comment closing a line of a flow value, or "". A flow
// value holding a quoted `#` is not read for one.
func lineComment(line string) string {
	if strings.ContainsAny(line, `'"`) {
		return ""
	}
	if _, comment, found := strings.Cut(line, " #"); found {
		return "#" + comment
	}
	return ""
}

// ownCondition is a custom job's `if:` without the guard that forge wrote into
// it, in the current spelling or an earlier one.
func ownCondition(value string) string {
	bare := bareExpression(value)
	if match := writtenGuardRE.FindStringSubmatch(bare); match != nil {
		return match[1]
	}
	for _, guard := range earlierGuards {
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
