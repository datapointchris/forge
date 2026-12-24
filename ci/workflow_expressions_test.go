package ci

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A draft's own events start no job, and marking it ready starts every one.
// The custom job is held to the same guard as the generated ones.
func TestEveryJobSkipsADraftAndRunsOnceItIsReady(t *testing.T) {
	custom := map[string]string{"after:all": "# > custom:after:all - k3s\n  k3s:\n    runs-on: " + string(hostedRunner(t)) + "\n    steps:\n      - run: go test"}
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
		Jobs map[string]struct {
			If string `yaml:"if"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		t.Fatalf("the workflow does not parse: %v", err)
	}
	if !slices.Contains(parsed.On.PullRequest.Types, "ready_for_review") {
		t.Errorf("pull_request runs on %v, which never starts a run when a draft is marked ready", parsed.On.PullRequest.Types)
	}
	for _, name := range []string{"go", "vue-web", AddedFindingsJob, "k3s"} {
		if _, ok := parsed.Jobs[name]; !ok {
			t.Fatalf("no %s job to read", name)
		}
	}
	draft := pullRequestEvent("validate.yml", true, "opened")
	ready := pullRequestEvent("validate.yml", false, "ready_for_review")
	release := callerEvent("push", "release.yml")
	for name, job := range parsed.Jobs {
		if condition(t, job.If, draft) {
			t.Errorf("%s runs on a draft's event", name)
		}
		if !condition(t, job.If, ready) || !condition(t, job.If, release) {
			t.Errorf("%s skips a ready pull request or a release, with if: %q", name, job.If)
		}
	}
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
// workflow writes: literals, context paths, ==, !=, !, && and || with their
// operand-returning results, parentheses, and contains().
func evaluate(t *testing.T, expression string, ctx map[string]any) any {
	t.Helper()
	p := &exprParser{tokens: exprTokens.FindAllString(expression, -1), ctx: ctx}
	value := p.or()
	if p.err != nil || p.at < len(p.tokens) {
		t.Fatalf("cannot evaluate %q: %v at token %d", expression, p.err, p.at)
	}
	return value
}

var exprTokens = regexp.MustCompile(`'(?:[^']|'')*'|==|!=|&&|\|\||[!(),]|[A-Za-z_][A-Za-z0-9_.-]*|[0-9]+`)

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
	case token == "contains" && p.peek() == "(":
		p.next()
		haystack := p.or()
		if p.next() != "," {
			p.err = fmt.Errorf("contains takes two arguments")
		}
		needle := p.or()
		if p.next() != ")" {
			p.err = fmt.Errorf("unclosed contains")
		}
		return strings.Contains(strings.ToLower(text(haystack)), strings.ToLower(text(needle)))
	case token != "" && token[0] >= '0' && token[0] <= '9':
		number, _ := strconv.ParseFloat(token, 64)
		return number
	case token != "":
		var value any = p.ctx
		for _, part := range strings.Split(token, ".") {
			object, _ := value.(map[string]any)
			value = object[part]
		}
		return value
	}
	p.err = fmt.Errorf("unexpected end")
	return nil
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
