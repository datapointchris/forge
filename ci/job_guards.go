package ci

import (
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DraftGuard holds where a run is not a draft pull request's. A draft's review
// round runs before its CI, and marking it ready starts the one run that tests
// it. jobGuard joins it to every job's other terms.
const DraftGuard = "github.event_name != 'pull_request' || !github.event.pull_request.draft"

// AlreadyPassedJob names the job that answers whether a run of this workflow
// already passed the pushed commit's tree, and the block it is built from.
// Every other job needs it.
const AlreadyPassedJob = "already-passed"

// validationRuns holds where the shared workflow's validation jobs run. A
// call for the main scope's caches alone runs none of them.
const validationRuns = "!" + mainCachesOnly

// alreadyPassedRuns holds where AlreadyPassedJob runs. A release calls this
// workflow on a push. A pull request's run tests its own tree, so the job
// skips there.
const alreadyPassedRuns = "github.event_name == 'push' && " + validationRuns

// notAlreadyPassed holds where gate found no passed run of this tree, through
// the passed output that AlreadyPassedJob sets and the shared workflow passes
// on. The output is empty where the job skipped or failed, or where the
// shared workflow's release names no such output, so every job runs.
func notAlreadyPassed(gate string) string {
	return "needs." + gate + ".outputs.passed != 'true'"
}

// canceledCheck is GitHub's status function that holds once a run is
// canceled. always() would start a job in a canceled run.
const canceledCheck = "cancelled()" //nolint:misspell // GitHub's spelling of its own function, which an expression must name

// statusFunctionRE matches a status check function. GitHub prepends success()
// to a job's condition that names none.
var statusFunctionRE = regexp.MustCompile(`\b(?:success|failure|always|` + strings.TrimSuffix(canceledCheck, "()") + `)\s*\(`)

// jobGuard is the `if:` of a shared workflow's validation job, which needs
// AlreadyPassedJob beside needs. The job skips a call for the main scope's
// caches alone, where AlreadyPassedJob skips too.
func jobGuard(needs []string, own string) string {
	return guardBehind(AlreadyPassedJob, needs, own, validationRuns)
}

// guardBehind is the `if:` of a job that needs gate beside needs, its other
// needs, and joins own, the job's own condition. own is the last term,
// parenthesized whole, and no other term ends the guard parenthesized, so
// ownTerm reads own back from any guard written with guardMarker above it.
//
// GitHub's implicit success() would skip the job wherever AlreadyPassedJob
// skipped, as on every pull request. So where own names no status function,
// the guard opens with the negated canceledCheck and requires each other
// need's success itself, as success() would. Behind ValidateJob it requires
// that job's success too, because the job follows the validation. Where own
// names a status function, that function decides. Each of also is a term of
// forge's own after the gate's.
func guardBehind(gate string, needs []string, own string, also ...string) string {
	terms := append([]string{"(" + DraftGuard + ")", notAlreadyPassed(gate)}, also...)
	if !statusFunctionRE.MatchString(own) {
		terms = append([]string{"!" + canceledCheck}, terms...)
		if gate == ValidateJob {
			needs = append([]string{gate}, needs...)
		}
		for _, need := range needs {
			terms = append(terms, "needs."+need+".result == 'success'")
		}
	}
	if own != "" {
		terms = append(terms, "("+own+")")
	}
	return "${{ " + strings.Join(terms, " && ") + " }}"
}

// concurrencyFor keys a pull request's runs to its number where ownRun holds,
// so a newer push cancels the run in progress. Only a push cancels. Marking a
// draft ready tests the same commit, so its run waits for the draft's run to
// end rather than cancel it. Any other run is keyed to its own run, so nothing
// cancels it. A caller's group differs, because GitHub cancels a called
// workflow that shares its caller's group as a deadlock. A call for the main
// scope's caches alone takes a group of its own, so it never waits for the
// validation that its caller runs beside it.
func concurrencyFor(ownRun string) []string {
	return []string{
		"# A newer push to a pull request cancels its run in progress. A run another",
		"# workflow calls, such as a release, is keyed to its own run, so nothing",
		"# cancels it. A call for the main scope's caches is grouped apart from the",
		"# validation beside it.",
		"concurrency:",
		"  group: validate-${{ " + ownRun + " && github.event.pull_request.number || github.run_id }}${{ " + mainCachesOnly + " && '-" + MainCachesJob + "' || '' }}",
		"  cancel-in-progress: ${{ " + ownRun + " && github.event.action == 'synchronize' }}",
	}
}

// guardMarker is the whole line forge writes above each custom job's `if:`
// that holds jobGuard. It records that write. Under it, ownTerm reads the
// job's own condition back, and every other term is forge's, whatever forge's
// terms said when it wrote them. So a changed guard replaces the one written
// before rather than stacking on it.
const guardMarker = "# forge guard: the job's own condition is the last term"

// unmarkedGuards holds each guard that forge wrote into a custom job with no
// guardMarker above it, as `G` alone or as `(G) && (own)`. Each is the text
// forge wrote, so it holds when DraftGuard changes.
var unmarkedGuards = []string{"github.event_name != 'pull_request' || !github.event.pull_request.draft"}

// guardCustomJobs gives each job in an after:all section the guard behind gate,
// and gate among its needs, in place of an AlreadyPassedJob that an earlier
// generation named there. A one-line `if:` becomes guardMarker and the guard
// joined to the job's own condition. A guard forge wrote before is replaced,
// and a job already holding the current one is left alone, so a regeneration
// settles. A multi-line `if:`, a `needs:` in a shape other than a name or a
// list of names, or a section that does not parse as jobs, is returned as
// written.
func guardCustomJobs(section, gate string) string {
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
		needs, needsEdit, ok := gateNeed(job, lines, indent, gate)
		if !ok {
			continue
		}
		var own, comment, needsLine string
		marked := condition != nil && ifKey.Line >= 2 && strings.TrimSpace(lines[ifKey.Line-2]) == guardMarker
		if condition != nil {
			own = ownCondition(condition.Value, marked)
			if condition.LineComment != "" {
				comment = " " + condition.LineComment
			}
		}
		if _, value := mappingEntry(job, "needs"); value == nil {
			needsLine = "\n" + indent + "needs: " + gate
		}
		text := indent + "if: " + guardBehind(gate, needs, own) + comment
		marker := indent + guardMarker + "\n"
		switch {
		case condition == nil:
			edits = append(edits, lineEdit{line: key.Line, text: marker + text + needsLine})
		case !marked:
			edits = append(edits, lineEdit{line: ifKey.Line, replace: true, text: marker + text + needsLine})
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

// gateNeed reads a custom job's needs, without gate and without an
// AlreadyPassedJob that an earlier generation named in gate's place, and the
// edit that names gate in that `needs:`. A job with no `needs:` gets none here,
// because the guard's edit writes the line. ok is false for a shape that cannot
// take the name: anything but one name, a flow list on one line, or a block
// list of names.
func gateNeed(job *yaml.Node, lines []string, indent, gate string) (needs []string, edit *lineEdit, ok bool) {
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
	var replaced *yaml.Node
	for _, item := range items {
		if item.Kind != yaml.ScalarNode {
			return nil, nil, false
		}
		switch item.Value {
		case gate:
			listed = true
		case AlreadyPassedJob:
			replaced = item
		default:
			needs = append(needs, item.Value)
		}
	}
	switch {
	case listed && replaced == nil:
		return needs, nil, true
	case listed:
		return nil, nil, false
	}
	if value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0 {
		if replaced != nil {
			return needs, &lineEdit{line: replaced.Line, replace: true, text: strings.Repeat(" ", replaced.Column-3) + "- " + gate}, true
		}
		last := items[len(items)-1]
		return needs, &lineEdit{line: last.Line, text: strings.Repeat(" ", last.Column-3) + "- " + gate}, true
	}
	for _, item := range items {
		if item.Line != key.Line {
			return nil, nil, false
		}
	}
	text := indent + "needs: " + gate
	if len(needs) > 0 {
		text = indent + "needs: [" + strings.Join(append(slices.Clone(needs), gate), ", ") + "]"
	}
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
// it. marked says guardMarker sits above the `if:`.
func ownCondition(value string, marked bool) string {
	bare := bareExpression(value)
	if marked {
		return ownTerm(bare)
	}
	for _, guard := range unmarkedGuards {
		if bare == guard {
			return ""
		}
		if rest, ok := strings.CutPrefix(bare, "("+guard+") && ("); ok && strings.HasSuffix(rest, ")") {
			return strings.TrimSuffix(rest, ")")
		}
	}
	return bare
}

// ownTerm is the inside of an expression's last top-level `&&` term where
// that term is parenthesized whole, or "". It reads past parentheses and
// quoted strings, so an own condition holding `&&` stays whole.
func ownTerm(expression string) string {
	last := 0
	outsideQuotes(expression, func(i, depth int) bool {
		if depth == 0 && strings.HasPrefix(expression[i:], " && ") {
			last = i + len(" && ")
		}
		return true
	})
	term := expression[last:]
	if !strings.HasPrefix(term, "(") {
		return ""
	}
	closes := -1
	outsideQuotes(term, func(i, depth int) bool {
		if depth == 0 && term[i] == ')' {
			closes = i
			return false
		}
		return true
	})
	if closes != len(term)-1 {
		return ""
	}
	return term[1:closes]
}

// outsideQuotes calls visit at each byte of expression outside a quoted
// string, with the depth of parentheses around it, until visit returns false.
// A parenthesis counts at the depth outside it.
func outsideQuotes(expression string, visit func(i, depth int) bool) {
	depth, quoted := 0, false
	for i := 0; i < len(expression); i++ {
		c := expression[i]
		if c == '\'' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		if c == ')' {
			depth--
		}
		if !visit(i, depth) {
			return
		}
		if c == '(' {
			depth++
		}
	}
}

// bareExpression is an `if:` value without the ${{ }} around it.
func bareExpression(value string) string {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, "${{") && strings.HasSuffix(trimmed, "}}") {
		return strings.TrimSpace(trimmed[3 : len(trimmed)-2])
	}
	return trimmed
}
