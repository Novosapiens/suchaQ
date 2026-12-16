// Command driver runs suchak's end-to-end test inside the e2e compose stack.
//
// It sets up Forgejo and Woodpecker the way a person would (an OAuth app, a
// login, an API token, two repos), pushes the same pipeline to a repo built on
// the docker backend and one built on the local backend, waits for both, and
// then checks the traces Jaeger received against what Woodpecker reports.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
)

const (
	forgejo  = "http://forgejo:3000"
	wp       = "http://woodpecker:8000"
	jaeger   = "http://jaeger:16686"
	user     = "e2e"
	password = "e2e-password-123"
)

var failures []string

func check(ok bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if ok {
		fmt.Println("  ok   ", msg)
		return
	}
	fmt.Println("  FAIL ", msg)
	failures = append(failures, msg)
}

func fatal(err error) {
	fmt.Println("FATAL:", err)
	os.Exit(2)
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	step("waiting for Forgejo")
	must(waitOK(ctx, forgejo+"/api/healthz"))
	must(waitFor(ctx, "the e2e user", func() bool {
		return do(ctx, nil, "GET", forgejo+"/api/v1/user", nil, basic(), nil) == nil
	}))

	step("making Woodpecker's OAuth app in Forgejo")
	var app struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	must(do(ctx, nil, "POST", forgejo+"/api/v1/user/applications/oauth2", map[string]any{
		"name": "woodpecker", "redirect_uris": []string{wp + "/authorize"}, "confidential_client": true,
	}, basic(), &app))
	must(os.WriteFile("/shared/client", []byte(app.ClientID), 0o644))
	must(os.WriteFile("/shared/secret.tmp", []byte(app.ClientSecret), 0o644))
	must(os.Rename("/shared/secret.tmp", "/shared/secret"))

	step("waiting for Woodpecker")
	must(waitOK(ctx, wp+"/healthz"))

	step("logging in to Woodpecker through Forgejo, and making an API token")
	token, err := login(ctx)
	must(err)
	auth := bearer(token)

	step("waiting for both agents")
	agentIDs := map[string]int64{}
	must(waitFor(ctx, "agents agent-docker and agent-local", func() bool {
		var agents []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			LastContact int64  `json:"last_contact"`
		}
		if do(ctx, nil, "GET", wp+"/api/agents", nil, auth, &agents) != nil {
			return false
		}
		for _, a := range agents {
			if a.LastContact > 0 {
				agentIDs[a.Name] = a.ID
			}
		}
		return agentIDs["agent-docker"] > 0 && agentIDs["agent-local"] > 0
	}))

	results := map[string][]string{}
	for _, backend := range []string{"docker", "local"} {
		step("backend " + backend + ": pushing a pipeline")
		r := runPipeline(ctx, auth, backend)
		step("backend " + backend + ": checking the trace")
		results[backend] = verify(ctx, auth, backend, r)
	}

	step("both backends")
	check(equal(results["docker"], results["local"]), "the docker and local backends send traces of the same shape\n         docker: %v\n         local:  %v", results["docker"], results["local"])

	fmt.Println()
	if len(failures) > 0 {
		fmt.Printf("FAILED: %d checks\n", len(failures))
		os.Exit(1)
	}
	fmt.Println("PASSED")
}

func step(s string) { fmt.Printf("\n== %s\n", s) }

func must(err error) {
	if err != nil {
		fatal(err)
	}
}

// ---- HTTP ----

type authFn func(*http.Request)

func basic() authFn { return func(r *http.Request) { r.SetBasicAuth(user, password) } }
func bearer(t string) authFn {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+t) }
}

var plain = &http.Client{Timeout: 30 * time.Second}

func do(ctx context.Context, c *http.Client, method, u string, body any, auth authFn, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != nil {
		auth(req)
	}
	if c == nil {
		c = plain
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, u, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		if s, ok := out.(*string); ok {
			*s = string(b)
			return nil
		}
		return json.Unmarshal(b, out)
	}
	return nil
}

func waitFor(ctx context.Context, what string, ok func() bool) error {
	for {
		if ok() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for %s", what)
		case <-time.After(time.Second):
		}
	}
}

func waitOK(ctx context.Context, u string) error {
	return waitFor(ctx, u, func() bool { return do(ctx, nil, "GET", u, nil, nil, nil) == nil })
}

// ---- login ----

var (
	hiddenInput = regexp.MustCompile(`<input[^>]*type="hidden"[^>]*>`)
	attrName    = regexp.MustCompile(`name="([^"]*)"`)
	attrValue   = regexp.MustCompile(`value="([^"]*)"`)
	wpCSRF      = regexp.MustCompile(`WOODPECKER_CSRF = "([^"]*)"`)
)

func hiddenFields(page string) url.Values {
	v := url.Values{}
	for _, in := range hiddenInput.FindAllString(page, -1) {
		n, val := attrName.FindStringSubmatch(in), attrValue.FindStringSubmatch(in)
		if n != nil && val != nil {
			v.Set(n[1], html.UnescapeString(val[1]))
		}
	}
	return v
}

func get(ctx context.Context, c *http.Client, u string) (string, string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.Request.URL.String(), nil
}

func postForm(ctx context.Context, c *http.Client, u string, form url.Values) (string, string, error) {
	req, _ := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", "", fmt.Errorf("POST %s: HTTP %d", u, resp.StatusCode)
	}
	return string(b), resp.Request.URL.String(), nil
}

// login does what a person does in a browser: sign in to Forgejo, start
// Woodpecker's login, grant the OAuth app, and ask Woodpecker for a token.
func login(ctx context.Context) (string, error) {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Timeout: 30 * time.Second}

	page, _, err := get(ctx, c, forgejo+"/user/login")
	if err != nil {
		return "", err
	}
	form := hiddenFields(page)
	form.Set("user_name", user)
	form.Set("password", password)
	if _, _, err := postForm(ctx, c, forgejo+"/user/login", form); err != nil {
		return "", fmt.Errorf("forgejo login: %w", err)
	}

	page, at, err := get(ctx, c, wp+"/authorize")
	if err != nil {
		return "", err
	}
	if strings.Contains(at, "/login/oauth/authorize") {
		// Forgejo asks once whether to grant the app.
		form := hiddenFields(page)
		form.Set("granted", "true")
		if _, at, err = postForm(ctx, c, forgejo+"/login/oauth/grant", form); err != nil {
			return "", fmt.Errorf("granting the OAuth app: %w", err)
		}
	}
	if !strings.HasPrefix(at, wp) {
		return "", fmt.Errorf("the login ended at %s, not at Woodpecker", at)
	}

	js, _, err := get(ctx, c, wp+"/web-config.js")
	if err != nil {
		return "", err
	}
	m := wpCSRF.FindStringSubmatch(js)
	if m == nil || m[1] == "" {
		return "", errors.New("not logged in to Woodpecker: web-config.js has no CSRF token")
	}
	var token string
	err = do(ctx, c, "POST", wp+"/api/user/token", nil, func(r *http.Request) { r.Header.Set("X-CSRF-TOKEN", m[1]) }, &token)
	return strings.TrimSpace(token), err
}

// ---- the pipeline ----

func workflows(backend string) map[string]string {
	image, tools, suchak := "alpine:3.22", "suchak-e2e-tools", "suchak:e2e"
	if backend == "local" {
		image, tools, suchak = "sh", "sh", "suchak"
	}
	return map[string]string{
		".woodpecker/lint.yaml": fmt.Sprintf(`labels:
  backend: %[1]s
steps:
  - name: lint
    image: %[2]s
    commands:
      - echo linting
      - exit 1
  - name: after
    image: %[2]s
    commands:
      - echo never runs
`, backend, image),
		".woodpecker/test.yaml": fmt.Sprintf(`labels:
  backend: %[1]s
steps:
  - name: unit
    image: %[2]s
    commands:
      - e2e-unit
`, backend, tools),
		".woodpecker/trace.yaml": fmt.Sprintf(`labels:
  backend: %[1]s
runs_on: [success, failure]
depends_on: [lint, test]
skip_clone: true
steps:
  - name: trace
    image: %[2]s
    settings:
      otlp_endpoint: http://jaeger:4318
      woodpecker_token:
        from_secret: woodpecker_token
      log_spans:
        - name: engine wait
          start: 'asked the engine at (?P<t>\S+)'
          end: 'container started at (?P<t>\S+)'
          steps: [unit]
  - name: trace-dead
    image: %[2]s
    settings:
      otlp_endpoint: http://nowhere.invalid:4318
      send_seconds: 3
      woodpecker_token:
        from_secret: woodpecker_token
`, backend, suchak),
	}
}

type wpRepo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
}

type wpStep struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	ExitCode int    `json:"exit_code"`
}

type wpPipeline struct {
	Number    int64  `json:"number"`
	Status    string `json:"status"`
	Created   int64  `json:"created"`
	Workflows []struct {
		Name     string   `json:"name"`
		State    string   `json:"state"`
		Children []wpStep `json:"children"`
	} `json:"workflows"`
}

type run struct {
	repo     wpRepo
	pipeline wpPipeline
}

func runPipeline(ctx context.Context, auth authFn, backend string) run {
	name := "app-" + backend
	var fr struct {
		ID int64 `json:"id"`
	}
	must(do(ctx, nil, "POST", forgejo+"/api/v1/user/repos", map[string]any{
		"name": name, "auto_init": true, "default_branch": "main",
	}, basic(), &fr))

	var repo wpRepo
	must(do(ctx, nil, "POST", fmt.Sprintf("%s/api/repos?forge_remote_id=%d", wp, fr.ID), nil, auth, &repo))
	tokenImage := "suchak:e2e"
	if backend == "local" {
		tokenImage = "suchak"
	}
	must(do(ctx, nil, "POST", fmt.Sprintf("%s/api/repos/%d/secrets", wp, repo.ID), map[string]any{
		"name": "woodpecker_token", "value": currentToken(auth), "events": []string{"push", "manual"},
		"images": []string{tokenImage},
	}, auth, nil))

	var files []map[string]string
	wf := workflows(backend)
	paths := make([]string, 0, len(wf))
	for p := range wf {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		files = append(files, map[string]string{"operation": "create", "path": p, "content": base64.StdEncoding.EncodeToString([]byte(wf[p]))})
	}
	must(do(ctx, nil, "POST", fmt.Sprintf("%s/api/v1/repos/%s/%s/contents", forgejo, user, name), map[string]any{
		"branch": "main", "message": "e2e pipeline", "files": files,
	}, basic(), nil))

	var p wpPipeline
	must(waitFor(ctx, "pipeline of "+name+" to finish", func() bool {
		var list []wpPipeline
		if do(ctx, nil, "GET", fmt.Sprintf("%s/api/repos/%d/pipelines", wp, repo.ID), nil, auth, &list) != nil || len(list) == 0 {
			return false
		}
		if do(ctx, nil, "GET", fmt.Sprintf("%s/api/repos/%d/pipelines/%d", wp, repo.ID, list[0].Number), nil, auth, &p) != nil {
			return false
		}
		switch p.Status {
		case "success", "failure", "error", "killed", "declined":
			return true
		}
		return false
	}))
	fmt.Printf("  pipeline %s #%d ended: %s\n", repo.FullName, p.Number, p.Status)
	return run{repo: repo, pipeline: p}
}

// currentToken pulls the token back out of an authFn.
func currentToken(auth authFn) string {
	r, _ := http.NewRequest("GET", "http://x", nil)
	auth(r)
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func stepLog(ctx context.Context, auth authFn, r run, stepID int64) string {
	var entries []struct {
		Data []byte `json:"data"`
	}
	if err := do(ctx, nil, "GET", fmt.Sprintf("%s/api/repos/%d/logs/%d/%d", wp, r.repo.ID, r.pipeline.Number, stepID), nil, auth, &entries); err != nil {
		return "(could not read log: " + err.Error() + ")"
	}
	var b strings.Builder
	for _, e := range entries {
		b.Write(e.Data)
		b.WriteByte('\n')
	}
	return b.String()
}

// logWith reads a step's log until it holds want, for up to 10 seconds:
// agents send a step's last log lines a little after the step ends.
func logWith(ctx context.Context, auth authFn, r run, stepID int64, want string) string {
	var l string
	for range 10 {
		if l = stepLog(ctx, auth, r, stepID); strings.Contains(l, want) {
			break
		}
		time.Sleep(time.Second)
	}
	return l
}

// ---- checking the trace ----

type jSpan struct {
	TraceID       string `json:"traceID"`
	SpanID        string `json:"spanID"`
	OperationName string `json:"operationName"`
	References    []struct {
		RefType string `json:"refType"`
		SpanID  string `json:"spanID"`
	} `json:"references"`
	StartTime int64 `json:"startTime"` // microseconds
	Duration  int64 `json:"duration"`  // microseconds
	Tags      []struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	} `json:"tags"`
}

func (s *jSpan) parent() string {
	for _, r := range s.References {
		if r.RefType == "CHILD_OF" {
			return r.SpanID
		}
	}
	return ""
}

func (s *jSpan) tag(k string) string {
	for _, t := range s.Tags {
		if t.Key == k {
			return fmt.Sprint(t.Value)
		}
	}
	return ""
}

func (s *jSpan) isError() bool { return s.tag("otel.status_code") == "ERROR" }

var traceparentLine = regexp.MustCompile(`TRACEPARENT=00-([0-9a-f]{32})-([0-9a-f]{16})-01`)

func verify(ctx context.Context, auth authFn, backend string, r run) []string {
	p := r.pipeline
	steps := map[string]wpStep{}
	wfState := map[string]string{}
	for _, w := range p.Workflows {
		wfState[w.Name] = w.State
		for _, s := range w.Children {
			steps[w.Name+"/"+s.Name] = s
		}
	}
	for path, s := range steps {
		if s.State != "success" && s.State != "skipped" && path != "lint/lint" {
			fmt.Printf("  step %s ended %s; its log:\n%s\n", path, s.State, indent(stepLog(ctx, auth, r, s.ID)))
		}
	}
	check(p.Status == "failure", "the pipeline failed, as lint exits 1 (status %s)", p.Status)
	check(wfState["lint"] == "failure" && wfState["test"] == "success" && wfState["trace"] == "success",
		"workflows: lint failure, test success, trace success (got %v)", wfState)

	traceLog := logWith(ctx, auth, r, steps["trace/trace"].ID, "suchak: sent")
	check(strings.Contains(traceLog, "suchak: sent"), "the trace step says it sent the trace:\n%s", indent(traceLog))
	deadLog := logWith(ctx, auth, r, steps["trace/trace-dead"].ID, "did not take the trace")
	check(steps["trace/trace-dead"].State == "success" && strings.Contains(deadLog, "did not take the trace"),
		"with no collector, the step passes and says why (%s):\n%s", steps["trace/trace-dead"].State, indent(deadLog))

	key := ids.Key{Repo: r.repo.FullName, Number: p.Number, Created: p.Created}
	trace := key.Trace().String()
	unitLog := logWith(ctx, auth, r, steps["test/unit"].ID, "TRACEPARENT=")
	tp := traceparentLine.FindStringSubmatch(unitLog)
	check(tp != nil, "the unit step printed a TRACEPARENT")
	if tp != nil {
		check(tp[1] == trace, "the step's TRACEPARENT names the pipeline's trace (%s)", tp[1])
	}

	var resp struct {
		Data []struct {
			Spans []jSpan `json:"spans"`
		} `json:"data"`
	}
	_ = waitFor(ctx, "trace "+trace+" in Jaeger", func() bool {
		return do(ctx, nil, "GET", jaeger+"/api/traces/"+trace, nil, nil, &resp) == nil && len(resp.Data) > 0 && len(resp.Data[0].Spans) > 0
	})
	if len(resp.Data) == 0 {
		check(false, "Jaeger has trace %s", trace)
		return nil
	}
	spans := resp.Data[0].Spans
	byID := map[string]*jSpan{}
	for i := range spans {
		byID[spans[i].SpanID] = &spans[i]
	}
	path := func(s *jSpan) string {
		if pa, ok := byID[s.parent()]; ok && pa.parent() != "" {
			return pa.OperationName + "/" + s.OperationName
		}
		return s.OperationName
	}
	byPath := map[string]*jSpan{}
	var shape []string
	for i := range spans {
		s := &spans[i]
		byPath[path(s)] = s
		if !strings.HasPrefix(s.OperationName, "queued ") {
			mark := ""
			if s.isError() {
				mark = " (error)"
			}
			name := path(s)
			if s.parent() == "" {
				name = "<pipeline>"
			}
			shape = append(shape, name+mark)
		}
	}
	sort.Strings(shape)
	fmt.Printf("  Jaeger has %d spans in trace %s\n", len(spans), trace)

	root := byPath[fmt.Sprintf("%s #%d", r.repo.FullName, p.Number)]
	check(root != nil && root.SpanID == key.Root().String() && root.parent() == "", "a root span for the pipeline, with the scheme's id")
	if root == nil {
		return shape
	}
	check(root.tag("cicd.pipeline.result") == "failure" && root.isError(), "the root's result is failure, with status error")
	check(root.tag("cicd.pipeline.name") == "push" && root.tag("vcs.repository.name") == "app-"+backend,
		"the root carries the CI/CD attributes (event %q, repo %q)", root.tag("cicd.pipeline.name"), root.tag("vcs.repository.name"))
	for _, w := range []string{"lint", "test"} {
		s := byPath[w]
		check(s != nil && s.parent() == root.SpanID && s.SpanID == key.Workflow(w).String(), "workflow %s: a span under the root, with the scheme's id", w)
		if s != nil {
			check(s.tag("cicd.worker.name") == "agent-"+backend, "workflow %s ran on agent-%s (worker %q)", w, backend, s.tag("cicd.worker.name"))
		}
		if q := byPath["queued "+w]; q != nil {
			check(q.parent() == root.SpanID && q.tag("cicd.pipeline.run.state") == "pending", "queued %s: under the root, state pending", w)
		}
	}
	if tp != nil && byPath["test"] != nil {
		check(tp[2] == byPath["test"].SpanID, "the step's TRACEPARENT names the test workflow's span (%s, sent %s)", tp[2], byPath["test"].SpanID)
	}
	for _, sp := range []string{"lint/clone", "lint/lint", "test/clone", "test/unit"} {
		check(byPath[sp] != nil, "step %s has a span", sp)
	}
	if s := byPath["lint/lint"]; s != nil {
		check(s.isError() && s.tag("cicd.pipeline.task.run.result") == "failure" && s.tag("woodpecker.step.exit_code") == "1",
			"step lint/lint: failure, exit code 1, status error")
	}
	check(byPath["lint/after"] == nil, "the skipped step lint/after has no span (Woodpecker: %s)", steps["lint/after"].State)
	check(byPath["trace"] == nil, "suchak's own workflow has no span")
	if s := byPath["unit/engine wait"]; s != nil {
		if s.isError() {
			fmt.Printf("  engine wait has status error: %s\n  the unit step's log entries:\n", s.tag("otel.status_description"))
			var raw []json.RawMessage
			_ = do(ctx, nil, "GET", fmt.Sprintf("%s/api/repos/%d/logs/%d/%d", wp, r.repo.ID, r.pipeline.Number, steps["test/unit"].ID), nil, auth, &raw)
			for _, e := range raw {
				fmt.Println("         ", string(e))
			}
		}
		d := time.Duration(s.Duration) * time.Microsecond
		check(s.parent() == byPath["test/unit"].SpanID && d >= time.Second && d <= 4*time.Second && !s.isError(),
			"log span engine wait: under test/unit, %v long, no error", d)
	} else {
		check(false, "log span engine wait exists")
	}
	return shape
}

func indent(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "         (empty)"
	}
	return "         " + strings.ReplaceAll(s, "\n", "\n         ")
}

func equal(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
