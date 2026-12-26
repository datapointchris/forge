package ci

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A draft's own events start no job, and marking it ready starts every one but
// already-passed. A release's push starts already-passed, and every other job
// only where already-passed found no passed run of the push's tree. The step's
// own script answers each push, against the recorded API. The custom jobs are
// held to the same guard as the generated ones, whatever their own condition
// and needs.
func TestEveryJobSkipsADraftAndAPushWhoseTreeAlreadyPassed(t *testing.T) {
	runner := string(hostedRunner(t))
	custom := map[string]string{"after:all": "# > custom:after:all - k3s\n" +
		"  k3s:\n    runs-on: " + runner + "\n    steps:\n      - run: go test\n" +
		"  deploy:\n    needs: k3s\n    runs-on: " + runner + "\n    steps:\n      - run: deploy\n" +
		"  report:\n    if: always()\n    needs: [go]\n    runs-on: " + runner + "\n    steps:\n      - run: report"}
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", ".", "vue", "web"), "", custom, Gated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		On struct {
			PullRequest struct {
				Types []string `yaml:"types"`
			} `yaml:"pull_request"`
		} `yaml:"on"`
		Jobs map[string]jobStart `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	if !slices.Contains(parsed.On.PullRequest.Types, "ready_for_review") {
		t.Errorf("pull_request runs on %v, which never starts a run when a draft is marked ready", parsed.On.PullRequest.Types)
	}
	every := []string{AlreadyPassedJob, "go", "vue-web", AddedFindingsJob, "k3s", "deploy", "report"}
	cancels := []string{CancelJobPrefix + "go", CancelJobPrefix + "vue-web", CancelJobPrefix + AddedFindingsJob}
	if len(parsed.Jobs) != len(every)+len(cancels) {
		t.Fatalf("jobs %v, want %v and %v", slices.Sorted(maps.Keys(parsed.Jobs)), every, cancels)
	}
	allBut := func(skipped string) []string {
		return slices.DeleteFunc(slices.Clone(every), func(name string) bool { return name == skipped })
	}

	step := alreadyPassedStep(t)
	recorded := recordedAPI(t, step.title)
	answer := func(edit func(map[string]any)) func(t *testing.T) string {
		return func(t *testing.T) string {
			api := maps.Clone(recorded)
			edit(api)
			return runAlreadyPassed(t, step, api).passed
		}
	}
	release := callerEvent("push", "release.yml")
	for name, c := range map[string]struct {
		github  map[string]any
		passed  func(t *testing.T) string
		failing string
		started []string
	}{
		"a draft's event":             {pullRequestEvent("validate.yml", true, "opened")["github"].(map[string]any), nil, "", nil},
		"a pull request marked ready": {pullRequestEvent("validate.yml", false, "ready_for_review")["github"].(map[string]any), nil, "", allBut(AlreadyPassedJob)},
		"a pull request whose go job fails": {
			pullRequestEvent("validate.yml", false, "ready_for_review")["github"].(map[string]any), nil, "go",
			append(allBut(AlreadyPassedJob), CancelJobPrefix+"go"),
		},
		"a push whose already-passed job fails":           {release["github"].(map[string]any), func(*testing.T) string { return "" }, AlreadyPassedJob, every},
		"a push whose tree its pull request's run passed": {release["github"].(map[string]any), answer(func(map[string]any) {}), "", []string{AlreadyPassedJob}},
		"a push whose tree differs from the one its pull request's run tested": {release["github"].(map[string]any), answer(func(api map[string]any) {
			api["git/commits/"+recordedTested] = map[string]any{"sha": recordedTested, "tree": map[string]any{"sha": "0123456789abcdef0123456789abcdef01234567"}}
		}), "", every},
		"a push whose pull request's only run was a draft's": {release["github"].(map[string]any), answer(func(api map[string]any) {
			api["actions/runs/"+recordedRun+"/jobs?per_page=100"] = map[string]any{"jobs": []any{
				map[string]any{"name": "Go tests and vulnerabilities", "conclusion": "skipped"},
				map[string]any{"name": step.title, "conclusion": "skipped"},
			}}
		}), "", every},
	} {
		t.Run(name, func(t *testing.T) {
			passed := func() string { return c.passed(t) }
			if got := startedJobs(t, parsed.Jobs, map[string]any{"github": c.github}, passed, c.failing); !slices.Equal(got, sortedCopy(c.started)) {
				t.Errorf("started %v, want %v", got, sortedCopy(c.started))
			}
		})
	}
}

// jobStart is what decides whether GitHub starts a job: its condition and the
// jobs it needs, written as one name or a list.
type jobStart struct {
	If    string    `yaml:"if"`
	Needs needsList `yaml:"needs"`
}

type needsList []string

func (n *needsList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		*n = []string{node.Value}
		return nil
	}
	var names []string
	err := node.Decode(&names)
	*n = names
	return err
}

// startedJobs runs one run of jobs, as GitHub decides it, and names the jobs it
// started, sorted. Each started job passes but failing, which fails, and
// already-passed's output is what passed answers once it starts. GitHub prepends success() to a condition naming
// no status function, and success() holds where every needed job passed.
// failure() holds where any ancestor failed, as GitHub documents for a job.
func startedJobs(t *testing.T, jobs map[string]jobStart, event map[string]any, passed func() string, failing string) []string {
	t.Helper()
	results := map[string]map[string]any{}
	ancestorFailed := map[string]bool{}
	for len(results) < len(jobs) {
		progressed := false
		for name, job := range jobs {
			if results[name] != nil || slices.ContainsFunc(job.Needs, func(need string) bool { return results[need] == nil }) {
				continue
			}
			needs := map[string]any{}
			succeeded, failed := true, false
			for _, need := range job.Needs {
				needs[need] = results[need]
				succeeded = succeeded && results[need]["result"] == "success"
				failed = failed || results[need]["result"] == "failure" || ancestorFailed[need]
			}
			ancestorFailed[name] = failed
			condition := bareExpression(job.If)
			if !statusFunctionRE.MatchString(condition) {
				condition = "success() && (" + cmp.Or(condition, "true") + ")"
			}
			status := map[string]bool{"success": succeeded, "failure": failed, "always": true}
			ctx := maps.Clone(event)
			ctx["needs"], ctx["status"] = needs, status
			result := map[string]any{"result": "skipped", "outputs": map[string]any{}}
			if truthy(evaluate(t, condition, ctx)) {
				result["result"] = "success"
				if name == failing {
					result["result"] = "failure"
				}
				if name == AlreadyPassedJob {
					result["outputs"] = map[string]any{"passed": passed()}
				}
			}
			results[name] = result
			progressed = true
		}
		if !progressed {
			t.Fatalf("a job needs one that is not in the workflow: %v", jobs)
		}
	}
	var started []string
	for name, result := range results {
		if result["result"] != "skipped" {
			started = append(started, name)
		}
	}
	slices.Sort(started)
	return started
}

func sortedCopy(names []string) []string {
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	return sorted
}

// A newer push cancels a pull request's run in progress. Marking a draft ready
// tests the same commit, so it cancels nothing. forge's own release calls
// validate.yml on a push, and its run is keyed to itself, so nothing cancels
// it. A caller that a pull request starts is never canceled either.
func TestAPullRequestRunIsCanceledByANewerPushAndACallerNever(t *testing.T) {
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", "."), "", nil, Gated, nil, Everywhere(hostedRunner(t)))
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var parsed struct {
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}

	data, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatalf("forge's release workflow: %v", err)
	}
	var releaseWorkflow struct {
		On   map[string]any `yaml:"on"`
		Jobs map[string]struct {
			Uses string `yaml:"uses"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &releaseWorkflow); err != nil {
		t.Fatalf("release.yml does not parse: %v", err)
	}
	calls := false
	for _, job := range releaseWorkflow.Jobs {
		calls = calls || job.Uses == "./"+WorkflowPath
	}
	if !calls {
		t.Fatal("release.yml no longer calls validate.yml, so this test reads nothing")
	}
	for event := range releaseWorkflow.On {
		ctx := callerEvent(event, "release.yml")
		if group := interpolate(t, parsed.Concurrency.Group, ctx); group != "validate-4242" {
			t.Errorf("release on %s is grouped as %q, want its own run's group", event, group)
		}
		if condition(t, parsed.Concurrency.Cancel, ctx) {
			t.Errorf("release on %s cancels a run in progress", event)
		}
	}

	own := pullRequestEvent("validate.yml", false, "synchronize")
	if group := interpolate(t, parsed.Concurrency.Group, own); group != "validate-7" {
		t.Errorf("a pull request's own run is grouped as %q, want validate-7", group)
	}
	if !condition(t, parsed.Concurrency.Cancel, own) {
		t.Error("a newer push to a pull request leaves its stale run going")
	}
	if condition(t, parsed.Concurrency.Cancel, pullRequestEvent("validate.yml", false, "ready_for_review")) {
		t.Error("marking a draft ready cancels the run of the draft's own push")
	}
	caller := pullRequestEvent("checks.yml", false, "synchronize")
	if group := interpolate(t, parsed.Concurrency.Group, caller); group != "validate-4242" || condition(t, parsed.Concurrency.Cancel, caller) {
		t.Errorf("a caller a pull request starts shares the pull request's group %q, or is canceled", group)
	}
}

// pullRequestEvent is the github context of pull request 7's run of workflow,
// on the event action names.
func pullRequestEvent(workflow string, draft bool, action string) map[string]any {
	return map[string]any{"github": map[string]any{
		"event_name":   "pull_request",
		"workflow_ref": "datapointchris/forge/.github/workflows/" + workflow + "@refs/pull/7/merge",
		"run_id":       "4242",
		"event":        map[string]any{"action": action, "pull_request": map[string]any{"number": 7.0, "draft": draft}},
	}}
}

// callerEvent is the github context inside validate.yml when workflow, started
// by event, calls it.
func callerEvent(event, workflow string) map[string]any {
	return map[string]any{"github": map[string]any{
		"event_name":   event,
		"workflow_ref": "datapointchris/forge/.github/workflows/" + workflow + "@refs/heads/main",
		"run_id":       "4242",
		"event":        map[string]any{},
	}}
}

var interpolation = regexp.MustCompile(`\$\{\{(.*?)\}\}`)

// interpolate replaces each ${{ }} in value with what it evaluates to.
func interpolate(t *testing.T, value string, ctx map[string]any) string {
	t.Helper()
	return interpolation.ReplaceAllStringFunc(value, func(match string) string {
		return text(evaluate(t, interpolation.FindStringSubmatch(match)[1], ctx))
	})
}

// condition is an `if:` value's truth, with or without ${{ }} around it.
func condition(t *testing.T, value string, ctx map[string]any) bool {
	t.Helper()
	return truthy(evaluate(t, bareExpression(value), ctx))
}

// evaluate reads the subset of GitHub's expression language the generated
// workflows write: literals, context paths, ==, !=, !, && and || with their
// operand-returning results, parentheses, contains(), join(), format(),
// fromJSON() and a property path after it, and the status functions, which
// answer from ctx's status.
func evaluate(t *testing.T, expression string, ctx map[string]any) any {
	t.Helper()
	p := &exprParser{tokens: exprTokens.FindAllString(expression, -1), ctx: ctx}
	value := p.or()
	if p.err != nil || p.at < len(p.tokens) {
		t.Fatalf("cannot evaluate %q: %v at token %d", expression, p.err, p.at)
	}
	return value
}

var exprTokens = regexp.MustCompile(`'(?:[^']|'')*'|==|!=|&&|\|\||[!(),]|\.?[A-Za-z_][A-Za-z0-9_.-]*|[0-9]+`)

type exprParser struct {
	tokens []string
	at     int
	ctx    map[string]any
	err    error
}

func (p *exprParser) peek() string {
	if p.at < len(p.tokens) {
		return p.tokens[p.at]
	}
	return ""
}

func (p *exprParser) next() string {
	token := p.peek()
	p.at++
	return token
}

func (p *exprParser) or() any {
	left := p.and()
	for p.peek() == "||" {
		p.next()
		right := p.and()
		if !truthy(left) {
			left = right
		}
	}
	return left
}

func (p *exprParser) and() any {
	left := p.unary()
	for p.peek() == "&&" {
		p.next()
		right := p.unary()
		if truthy(left) {
			left = right
		}
	}
	return left
}

func (p *exprParser) unary() any {
	if p.peek() == "!" {
		p.next()
		return !truthy(p.unary())
	}
	left := p.primary()
	if op := p.peek(); op == "==" || op == "!=" {
		p.next()
		equal := strings.EqualFold(text(left), text(p.primary()))
		return equal == (op == "==")
	}
	return left
}

func (p *exprParser) primary() any {
	token := p.next()
	switch {
	case token == "(":
		value := p.or()
		if p.next() != ")" {
			p.err = fmt.Errorf("unclosed parenthesis")
		}
		return value
	case strings.HasPrefix(token, "'"):
		return strings.ReplaceAll(token[1:len(token)-1], "''", "'")
	case token == "true", token == "false":
		return token == "true"
	case token == "null":
		return nil
	case statusFunctionRE.MatchString(token+"(") && p.peek() == "(":
		p.next()
		if p.next() != ")" {
			p.err = fmt.Errorf("a status function takes no argument")
		}
		status, _ := p.ctx["status"].(map[string]bool)
		return status[token]
	case (token == "contains" || token == "join") && p.peek() == "(":
		p.next()
		first := p.or()
		if p.next() != "," {
			p.err = fmt.Errorf("%s takes two arguments", token)
		}
		second := p.or()
		if p.next() != ")" {
			p.err = fmt.Errorf("unclosed %s", token)
		}
		items, isList := first.([]any)
		if token == "join" {
			words := make([]string, len(items))
			for i, item := range items {
				words[i] = text(item)
			}
			return strings.Join(words, text(second))
		}
		if isList {
			return slices.ContainsFunc(items, func(item any) bool { return strings.EqualFold(text(item), text(second)) })
		}
		return strings.Contains(strings.ToLower(text(first)), strings.ToLower(text(second)))
	case token == "format" && p.peek() == "(":
		p.next()
		formatted := text(p.or())
		for i := 0; p.peek() == ","; i++ {
			p.next()
			formatted = strings.ReplaceAll(formatted, "{"+strconv.Itoa(i)+"}", text(p.or()))
		}
		if p.next() != ")" {
			p.err = fmt.Errorf("unclosed format")
		}
		return formatted
	case token == "fromJSON" && p.peek() == "(":
		p.next()
		var value any
		if err := json.Unmarshal([]byte(text(p.or())), &value); err != nil {
			p.err = err
		}
		if p.next() != ")" {
			p.err = fmt.Errorf("unclosed fromJSON")
		}
		if path, ok := strings.CutPrefix(p.peek(), "."); ok {
			p.next()
			return property(value, path)
		}
		return value
	case token != "" && token[0] >= '0' && token[0] <= '9':
		number, _ := strconv.ParseFloat(token, 64)
		return number
	case token != "":
		return property(p.ctx, token)
	}
	p.err = fmt.Errorf("unexpected end")
	return nil
}

// property is the value at a dotted path inside value, or nil where the path
// leaves the objects.
func property(value any, path string) any {
	for _, part := range strings.Split(path, ".") {
		object, _ := value.(map[string]any)
		value = object[part]
	}
	return value
}

func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return true
}

func text(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return fmt.Sprint(value)
}
