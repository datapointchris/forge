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

	"github.com/datapointchris/forge/config"
)

// The caller's validate job always starts, and the shared workflow skips its
// own jobs for a draft or a passed tree. A job the caller keeps whole runs
// beside validate and skips only a draft's events. An after:all job runs
// beside validate too, whatever the validation concludes, and skips a push
// whose tree the caller's own already-passed job found passed. The step's own
// script answers each push, against the recorded API. Each custom job is held
// to the guard whatever its own condition and needs.
func TestEveryJobSkipsADraftAndAPushWhoseTreeAlreadyPassed(t *testing.T) {
	runner := string(hostedRunner(t))
	custom := map[string]string{
		"before:vue-web": "      # > custom:before:vue-web - browsers\n      - run: echo browsers",
		"after:all": "# > custom:after:all - k3s\n" +
			"  k3s:\n    runs-on: " + runner + "\n    steps:\n      - run: go test\n" +
			"  deploy:\n    needs: k3s\n    runs-on: " + runner + "\n    steps:\n      - run: deploy\n" +
			"  report:\n    if: always()\n    needs: [deploy]\n    runs-on: " + runner + "\n    steps:\n      - run: report",
	}
	workflow, err := Generate(os.DirFS("blocks"), testManifest(t), comps("go", ".", "vue", "web"), "", custom, Gated, nil, Everywhere(hostedRunner(t)), DockerChecks{})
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
	every := []string{ValidateJob, "vue-web", "k3s", "deploy", "report"}
	pushed := append(slices.Clone(every), AlreadyPassedJob)
	if want := append(slices.Clone(pushed), CancelJobPrefix+"vue-web"); !slices.Equal(slices.Sorted(maps.Keys(parsed.Jobs)), sortedCopy(want)) {
		t.Fatalf("jobs %v, want %v", slices.Sorted(maps.Keys(parsed.Jobs)), sortedCopy(want))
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
	ready := pullRequestEvent("validate.yml", false, "ready_for_review")["github"].(map[string]any)
	release := callerEvent("push", "release.yml")["github"].(map[string]any)
	for name, c := range map[string]struct {
		github  map[string]any
		passed  func(t *testing.T) string
		failing string
		started []string
	}{
		"a draft's event":                                 {pullRequestEvent("validate.yml", true, "opened")["github"].(map[string]any), nil, "", []string{ValidateJob}},
		"a pull request marked ready":                     {ready, nil, "", every},
		"a pull request whose kept job fails":             {ready, nil, "vue-web", append(slices.Clone(every), CancelJobPrefix+"vue-web")},
		"a pull request whose shared jobs fail":           {ready, nil, ValidateJob, every},
		"a push whose tree its pull request's run passed": {release, answer(func(map[string]any) {}), "", []string{ValidateJob, "vue-web", AlreadyPassedJob}},
		"a push whose tree differs from the one its pull request's run tested": {release, answer(func(api map[string]any) {
			api["git/commits/"+recordedTested] = map[string]any{"sha": recordedTested, "tree": map[string]any{"sha": "0123456789abcdef0123456789abcdef01234567"}}
		}), "", pushed},
	} {
		t.Run(name, func(t *testing.T) {
			passed := func() string {
				if c.passed == nil {
					return ""
				}
				return c.passed(t)
			}
			if got := startedJobs(t, parsed.Jobs, map[string]any{"github": c.github}, passed, c.failing); !slices.Equal(got, sortedCopy(c.started)) {
				t.Errorf("started %v, want %v", got, sortedCopy(c.started))
			}
		})
	}
}

// A private repo's call that passes a job restoring a cache, such as the go
// job, has caches to fill. So its workflow runs on a push to main whether or
// not a release validates main, and that push run calls the shared workflow
// for the main scope's caches alone. Where a release validates main, every job
// of the validation skips the push run, and the release's call starts no
// caches. Where nothing else validates main, the push run validates too. A
// pull request never starts the caches.
//
// A call whose every job stays in the caller has caches to fill too, because
// each kept job restores the archives its shared job would. Its push run fills
// them just as a call passing the go stack does.
func TestOnlyTheWorkflowsOwnPushRunOnMainFillsTheMainScopesCaches(t *testing.T) {
	runners, err := RunnersFor(true, nil, testManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	ownPush := callerEvent("push", "validate.yml")["github"].(map[string]any)
	release := callerEvent("push", "release.yml")["github"].(map[string]any)
	ready := pullRequestEvent("validate.yml", false, "ready_for_review")["github"].(map[string]any)
	goAndVue := comps("go", ".", "vue", "web")
	pythonKept := comps("python", ".", "shell", ".", "actions", ".")
	for shape, c := range map[string]struct {
		components []config.Component
		preCommit  string
		custom     map[string]string
		fills      bool
		validation []string
		starts     map[ReleaseGating]map[string][]string
	}{
		"a call passing the go stack": {
			components: goAndVue,
			fills:      true,
			custom: map[string]string{
				"before:vue-web": "      # > custom:before:vue-web - browsers\n      - run: echo browsers",
				"after:all":      "# > custom:after:all - end to end\n  e2e:\n    runs-on: ubuntu-26.04\n    steps:\n      - run: echo e2e",
			},
			validation: []string{ValidateJob, "vue-web", "e2e"},
			starts: map[ReleaseGating]map[string][]string{
				Gated:   {"its own push run": {MainCachesJob}},
				Ungated: {"its own push run": {ValidateJob, "vue-web", "e2e", AlreadyPassedJob, MainCachesJob}},
			},
		},
		"a call whose every job stays in the caller": {
			components: pythonKept,
			preCommit:  owedConfig(t, pythonKept),
			custom:     keepWhole(pythonKept, nil),
			fills:      true,
			validation: []string{ValidateJob, JobName(pythonKept[0]), FloorsJobName(pythonKept[0]), HooksJob},
			starts: map[ReleaseGating]map[string][]string{
				Gated:   {"its own push run": {MainCachesJob}},
				Ungated: {"its own push run": {ValidateJob, JobName(pythonKept[0]), FloorsJobName(pythonKept[0]), HooksJob, MainCachesJob}},
			},
		},
	} {
		for gating, starts := range c.starts {
			starts["a pull request"] = c.validation
			if gating == Gated {
				starts["a release's call"] = c.validation
			}
			workflow, err := Generate(os.DirFS("blocks"), testManifest(t), c.components, c.preCommit, c.custom, gating, nil, runners, DockerChecks{})
			if err != nil {
				t.Fatalf("%s: Generate: %v", shape, err)
			}
			var parsed struct {
				On struct {
					Push struct {
						Branches []string `yaml:"branches"`
					} `yaml:"push"`
				} `yaml:"on"`
				Jobs map[string]jobStart `yaml:"jobs"`
			}
			if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
				t.Fatalf("%s: the workflow does not parse: %v", shape, err)
			}
			if _, has := parsed.Jobs[AlreadyPassedJob]; has && gating == Gated {
				starts["a release's call"] = append(slices.Clone(c.validation), AlreadyPassedJob)
			}
			_, ownPushRuns := starts["its own push run"]
			if wantPush := map[bool][]string{true: {"main"}}[ownPushRuns]; !slices.Equal(parsed.On.Push.Branches, wantPush) {
				t.Errorf("%s, gated %v: push runs on %v, want %v", shape, gating, parsed.On.Push.Branches, wantPush)
			}
			if _, has := parsed.Jobs[MainCachesJob]; has != c.fills {
				t.Errorf("%s, gated %v: a %s job is %v, want %v", shape, gating, MainCachesJob, has, c.fills)
			}
			if got, want := inputOf(workflow, CacheRegistryInput), "${{ vars."+CacheRegistryVariable+" }}"; got != want {
				t.Errorf("%s, gated %v: %s = %s, want %s", shape, gating, CacheRegistryInput, got, want)
			}
			if caches, err := CachesThroughRegistryVariable(workflow); err != nil || caches != c.fills {
				t.Errorf("%s, gated %v: CachesThroughRegistryVariable = %v, %v; want %v", shape, gating, caches, err, c.fills)
			}
			for name, github := range map[string]map[string]any{"its own push run": ownPush, "a release's call": release, "a pull request": ready} {
				want, ok := starts[name]
				if !ok {
					continue
				}
				got := slices.DeleteFunc(startedJobs(t, parsed.Jobs, map[string]any{"github": github}, func() string { return "" }, ""), func(job string) bool {
					return strings.HasPrefix(job, CancelJobPrefix)
				})
				if !slices.Equal(got, sortedCopy(want)) {
					t.Errorf("%s, gated %v, %s: started %v, want %v", shape, gating, name, got, sortedCopy(want))
				}
			}
		}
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
// started, sorted. Each started job passes but failing, which fails, and the
// passed output of already-passed, or of the validate job that calls it, is
// what passed answers once it starts. GitHub prepends success() to a condition naming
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
				if name == AlreadyPassedJob || name == ValidateJob {
					result["outputs"] = map[string]any{"passed": passed()}
				}
				if name == WarmMainCachesJob {
					result["outputs"] = map[string]any{filledOutput: "true"}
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

// pullRequestEvent is the github context of pull request 7's run of workflow,
// on the event action names.
func pullRequestEvent(workflow string, draft bool, action string) map[string]any {
	return map[string]any{"github": map[string]any{
		"event_name":   "pull_request",
		"ref":          "refs/pull/7/merge",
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
		"ref":          "refs/heads/main",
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
