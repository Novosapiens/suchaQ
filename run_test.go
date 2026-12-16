package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
	"github.com/Novosapiens/suchak/internal/woodpecker"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const token = "secret-token"

// fakeWoodpecker serves one repo and one pipeline.
func fakeWoodpecker(t *testing.T, p *woodpecker.Pipeline, logs map[int64][]woodpecker.LogEntry) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	send := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /api/repos/lookup/acme/app", auth(func(w http.ResponseWriter, r *http.Request) {
		send(w, woodpecker.Repo{ID: 9, Owner: "acme", Name: "app", FullName: "acme/app", ForgeURL: "https://forge.example/acme/app"})
	}))
	mux.HandleFunc("GET /api/repos/9/pipelines/42", auth(func(w http.ResponseWriter, r *http.Request) { send(w, p) }))
	reads := map[string]int{}
	var mu sync.Mutex
	mux.HandleFunc("GET /api/repos/9/logs/42/{step}", auth(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reads[r.PathValue("step")]++
		n := reads[r.PathValue("step")]
		mu.Unlock()
		// A step's last lines reach Woodpecker a little after the step ends.
		if n > 1 {
			for id, l := range lateLogs {
				if r.PathValue("step") == itoa(id) {
					send(w, l)
					return
				}
			}
		}
		for id, l := range logs {
			if r.PathValue("step") == itoa(id) {
				send(w, l)
				return
			}
		}
		send(w, []woodpecker.LogEntry{})
	}))
	mux.HandleFunc("GET /api/agents/1", auth(func(w http.ResponseWriter, r *http.Request) {
		send(w, woodpecker.Agent{ID: 1, Name: "linux-fast"})
	}))
	mux.HandleFunc("GET /api/agents/2", auth(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// lateLogs, when set, replaces a step's log from its second read on.
var lateLogs map[int64][]woodpecker.LogEntry

func init() { logWait = 50 * time.Millisecond }

func itoa(i int64) string { b, _ := json.Marshal(i); return string(b) }

// collector keeps every export it is sent.
type collector struct {
	mu      sync.Mutex
	got     []*collectorpb.ExportTraceServiceRequest
	raw     [][]byte
	headers []http.Header
}

func (c *collector) server(t *testing.T) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.raw = append(c.raw, body)
		c.headers = append(c.headers, r.Header.Clone())
		if r.Header.Get("Content-Type") == "application/x-protobuf" {
			var req collectorpb.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Errorf("collector: bad protobuf: %v", err)
			}
			c.got = append(c.got, &req)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (c *collector) spans(t *testing.T) []*tracepb.Span {
	t.Helper()
	if len(c.got) != 1 {
		t.Fatalf("collector got %d exports, want 1", len(c.got))
	}
	return c.got[0].ResourceSpans[0].ScopeSpans[0].Spans
}

// pipeline: two finished workflows of two steps each, a skipped step, and the
// running workflow suchak itself runs in.
func pipeline() *woodpecker.Pipeline {
	return &woodpecker.Pipeline{
		ID: 100, Number: 42, Event: "pull_request", Status: "running",
		Created: 1765000000, Commit: "abc123", Branch: "main", Ref: "refs/pull/7/head",
		Workflows: []*woodpecker.Workflow{
			{ID: 1, PID: 1, Name: "lint", State: "failure", Started: 1765000010, Finished: 1765000050, AgentID: 1,
				Children: []*woodpecker.Step{
					{ID: 11, PID: 2, Name: "clone", State: "success", Started: 1765000010, Finished: 1765000015, Type: "clone"},
					{ID: 12, PID: 3, Name: "lint", State: "failure", ExitCode: 1, Started: 1765000015, Finished: 1765000050, Type: "commands"},
				}},
			{ID: 2, PID: 4, Name: "test", State: "success", Started: 1765000005, Finished: 1765000100, AgentID: 2,
				Children: []*woodpecker.Step{
					{ID: 21, PID: 5, Name: "clone", State: "success", Started: 1765000005, Finished: 1765000008, Type: "clone"},
					{ID: 22, PID: 6, Name: "unit", State: "success", Started: 1765000008, Finished: 1765000100, Type: "commands"},
					{ID: 23, PID: 7, Name: "deploy", State: "skipped", Type: "commands"},
				}},
			{ID: 3, PID: 8, Name: "trace", State: "running", Started: 1765000101, AgentID: 1,
				Children: []*woodpecker.Step{{ID: 31, PID: 9, Name: "trace", State: "running", Started: 1765000101}}},
		},
	}
}

func env() Env {
	return Env{Repo: "acme/app", Number: 42, Created: 1765000000, Workflow: "trace",
		PipelineURL: "https://ci.example/repos/9/pipeline/42"}
}

func config(server, endpoint string) Config {
	return Config{Endpoint: endpoint, Protocol: "http/protobuf", ServiceName: "woodpecker",
		Server: server, Token: token, SendSeconds: 5, Headers: "x-api-key=k%3D1, team=ci"}
}

func hexOf(b []byte) string { return hex.EncodeToString(b) }

func attrs(s *tracepb.Span) map[string]string {
	m := map[string]string{}
	for _, kv := range s.Attributes {
		if _, isInt := kv.Value.Value.(*commonpb.AnyValue_IntValue); !isInt {
			m[kv.Key] = kv.Value.GetStringValue()
		} else {
			m[kv.Key] = itoa(kv.Value.GetIntValue())
		}
	}
	return m
}

func byName(t *testing.T, spans []*tracepb.Span) map[string]*tracepb.Span {
	t.Helper()
	m := map[string]*tracepb.Span{}
	for _, s := range spans {
		key := s.Name
		if a := attrs(s); a["woodpecker.workflow.name"] != "" {
			key = a["woodpecker.workflow.name"] + "/" + s.Name
		}
		if _, dup := m[key]; dup {
			t.Fatalf("two spans named %s", key)
		}
		m[key] = s
	}
	return m
}

// Acceptance 1, 2, 3, 4.
func TestTraceShapeIdsResultsAttributes(t *testing.T) {
	var c collector
	wp := fakeWoodpecker(t, pipeline(), nil)
	col := c.server(t)
	var out bytes.Buffer
	if err := run(context.Background(), config(wp.URL, col.URL), env(), http.DefaultClient, &out); err != nil {
		t.Fatal(err)
	}
	spans := c.spans(t)
	// 1 root + 2 queued + 2 workflow + 4 steps; the skipped step and the running trace workflow get none.
	if len(spans) != 9 {
		for _, s := range spans {
			t.Log(s.Name)
		}
		t.Fatalf("got %d spans, want 9", len(spans))
	}
	key := ids.Key{Repo: "acme/app", Number: 42, Created: 1765000000}
	n := byName(t, spans)
	root := n["acme/app #42"]
	want := map[string]ids.SpanID{
		"acme/app #42": key.Root(),
		"queued lint":  key.Queued("lint"), "queued test": key.Queued("test"),
		"lint": key.Workflow("lint"), "test": key.Workflow("test"),
		"lint/clone": key.Step("lint", "clone"), "lint/lint": key.Step("lint", "lint"),
		"test/clone": key.Step("test", "clone"), "test/unit": key.Step("test", "unit"),
	}
	parent := map[string]string{
		"queued lint": "acme/app #42", "queued test": "acme/app #42", "lint": "acme/app #42", "test": "acme/app #42",
		"lint/clone": "lint", "lint/lint": "lint", "test/clone": "test", "test/unit": "test",
	}
	for name, id := range want {
		s, ok := n[name]
		if !ok {
			t.Fatalf("no span %s", name)
		}
		if hexOf(s.TraceId) != key.Trace().String() {
			t.Errorf("%s: trace id %s", name, hexOf(s.TraceId))
		}
		if hexOf(s.SpanId) != id.String() {
			t.Errorf("%s: span id %s, want %s", name, hexOf(s.SpanId), id)
		}
		if p, ok := parent[name]; ok && hexOf(s.ParentSpanId) != hexOf(n[p].SpanId) {
			t.Errorf("%s: parent is not %s", name, p)
		}
	}
	if len(root.ParentSpanId) != 0 {
		t.Error("root span has a parent")
	}
	// Times.
	if root.StartTimeUnixNano != uint64(time.Unix(1765000000, 0).UnixNano()) || root.EndTimeUnixNano != uint64(time.Unix(1765000100, 0).UnixNano()) {
		t.Errorf("root runs %d..%d", root.StartTimeUnixNano, root.EndTimeUnixNano)
	}
	if q := n["queued lint"]; q.EndTimeUnixNano != uint64(time.Unix(1765000010, 0).UnixNano()) {
		t.Errorf("queued lint ends at %d", q.EndTimeUnixNano)
	}

	// 2: traceparent in a step equals what was sent.
	var tp bytes.Buffer
	if err := traceparent(Env{Repo: "acme/app", Number: 42, Created: 1765000000, Workflow: "test"}, false, &tp); err != nil {
		t.Fatal(err)
	}
	if got, w := strings.TrimSpace(tp.String()), "00-"+hexOf(root.TraceId)+"-"+hexOf(n["test"].SpanId)+"-01"; got != w {
		t.Errorf("traceparent %s, want %s", got, w)
	}

	// 3: results and status.
	for _, name := range []string{"lint/lint", "lint", "acme/app #42"} {
		s := n[name]
		if s.Status.Code != tracepb.Status_STATUS_CODE_ERROR {
			t.Errorf("%s: status %v, want error", name, s.Status.Code)
		}
	}
	if r := attrs(root)["cicd.pipeline.result"]; r != "failure" {
		t.Errorf("root result %q", r)
	}
	if r := attrs(n["lint/lint"])["cicd.pipeline.task.run.result"]; r != "failure" {
		t.Errorf("lint step result %q", r)
	}
	if s := n["test/unit"]; s.Status.Code == tracepb.Status_STATUS_CODE_ERROR {
		t.Error("a passing step has status error")
	}

	// 4: attributes.
	a := attrs(n["lint/lint"])
	for k, v := range map[string]string{
		"cicd.pipeline.name":              "pull_request",
		"cicd.pipeline.run.id":            "42",
		"cicd.pipeline.run.url.full":      "https://ci.example/repos/9/pipeline/42",
		"vcs.ref.head.revision":           "abc123",
		"vcs.change.id":                   "7",
		"vcs.repository.name":             "app",
		"vcs.repository.url.full":         "https://forge.example/acme/app",
		"cicd.pipeline.task.name":         "lint",
		"cicd.pipeline.task.run.id":       "12",
		"cicd.pipeline.task.run.url.full": "https://ci.example/repos/9/pipeline/42/3",
		"cicd.worker.name":                "linux-fast",
		"woodpecker.step.exit_code":       "1",
		"woodpecker.step.type":            "commands",
	} {
		if a[k] != v {
			t.Errorf("lint/lint %s = %q, want %q", k, a[k], v)
		}
	}
	if w := attrs(n["test"])["cicd.worker.name"]; w != "agent-2" {
		t.Errorf("an agent suchak may not read is named %q, want agent-2", w)
	}
	if !strings.Contains(out.String(), "trace id: "+key.Trace().String()) {
		t.Errorf("output does not name the trace: %s", out.String())
	}
	h := c.headers[0]
	if h.Get("x-api-key") != "k=1" || h.Get("team") != "ci" {
		t.Errorf("collector headers %v", h)
	}
}

// Acceptance 4: vcs.change.id only on a pull request.
func TestPushHasNoChangeID(t *testing.T) {
	p := pipeline()
	p.Event, p.Ref = "push", "refs/heads/main"
	var c collector
	wp := fakeWoodpecker(t, p, nil)
	col := c.server(t)
	if err := run(context.Background(), config(wp.URL, col.URL), env(), http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, s := range c.spans(t) {
		if _, ok := attrs(s)["vcs.change.id"]; ok {
			t.Fatalf("%s has vcs.change.id on a push", s.Name)
		}
	}
}

// Acceptance 3: a killed workflow is a cancellation.
func TestKilledIsCancellation(t *testing.T) {
	p := pipeline()
	p.Workflows[0].State, p.Workflows[0].Children[1].State = "success", "success"
	p.Workflows[1].State, p.Workflows[1].Children[1].State = "killed", "killed"
	var c collector
	wp := fakeWoodpecker(t, p, nil)
	col := c.server(t)
	if err := run(context.Background(), config(wp.URL, col.URL), env(), http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	n := byName(t, c.spans(t))
	if r := attrs(n["test"])["cicd.pipeline.task.run.result"]; r != "cancellation" {
		t.Errorf("killed workflow result %q", r)
	}
	if r := attrs(n["acme/app #42"])["cicd.pipeline.result"]; r != "cancellation" {
		t.Errorf("root result %q", r)
	}
}

// Acceptance 5.
func TestLogSpans(t *testing.T) {
	logs := map[int64][]woodpecker.LogEntry{
		22: {
			{Line: 0, Data: []byte("asked the engine at 2025-12-06T05:46:50Z\n")},
			{Line: 1, Data: []byte("container started at 2025-12-06T05:46:58Z\n")},
		},
		12: {
			{Line: 0, Data: []byte("asked the engine at 2025-12-06T05:46:56Z")},
		},
	}
	cfg := config("", "")
	cfg.LogSpans = `[{"name":"engine wait","start":"asked the engine at (?P<t>\\S+)","end":"container started at (?P<t>\\S+)"}]`
	var c collector
	wp := fakeWoodpecker(t, pipeline(), logs)
	col := c.server(t)
	cfg.Server, cfg.Endpoint = wp.URL, col.URL
	if err := run(context.Background(), cfg, env(), http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	spans := c.spans(t)
	n := byName(t, spans)
	whole, ok := n["test/engine wait"]
	if !ok {
		t.Fatal("no engine wait span under test/unit")
	}
	if hexOf(whole.ParentSpanId) != hexOf(n["test/unit"].SpanId) {
		t.Error("engine wait is not under its step")
	}
	if d := time.Duration(whole.EndTimeUnixNano - whole.StartTimeUnixNano); d != 8*time.Second {
		t.Errorf("engine wait lasts %v, want 8s", d)
	}
	if whole.Status.Code == tracepb.Status_STATUS_CODE_ERROR {
		t.Error("a complete log span has status error")
	}
	half, ok := n["lint/engine wait"]
	if !ok {
		t.Fatal("no engine wait span under lint/lint")
	}
	if half.Status.Code != tracepb.Status_STATUS_CODE_ERROR || !strings.Contains(half.Status.Message, "end marker") {
		t.Errorf("a half log span has status %v %q", half.Status.Code, half.Status.Message)
	}
	if half.EndTimeUnixNano != uint64(time.Unix(1765000050, 0).UnixNano()) {
		t.Error("a half log span does not end at its step's end")
	}
	if len(spans) != 11 {
		t.Errorf("got %d spans, want 11 (no log span for steps without markers)", len(spans))
	}
}

// Acceptance 6.
func TestUnreachableCollectorPasses(t *testing.T) {
	wp := fakeWoodpecker(t, pipeline(), nil)
	// A listener that accepts and never answers.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()
	cfg := config(wp.URL, "http://"+ln.Addr().String())
	cfg.SendSeconds = 1
	var out bytes.Buffer
	start := time.Now()
	if err := run(context.Background(), cfg, env(), http.DefaultClient, &out); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("run took %v with send_seconds 1", d)
	}
	if lines := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; lines != 1 || !strings.Contains(out.String(), "did not take the trace") {
		t.Errorf("output %q, want one line saying the send failed", out.String())
	}
}

// Acceptance 7, and the other wrong settings.
func TestWrongSettingsFail(t *testing.T) {
	cases := map[string]struct {
		edit func(*Config)
		want string
	}{
		"no token":      {func(c *Config) { c.Token = "" }, "woodpecker_token"},
		"no endpoint":   {func(c *Config) { c.Endpoint = "" }, "otlp_endpoint"},
		"bad endpoint":  {func(c *Config) { c.Endpoint = "collector:4318" }, "otlp_endpoint"},
		"bad protocol":  {func(c *Config) { c.Protocol = "grpc" }, "otlp_protocol"},
		"bad log spans": {func(c *Config) { c.LogSpans = `[{"name":"x","start":"a","end":"(?P<t>b)"}]` }, "(?P<t>"},
		"bad header":    {func(c *Config) { c.Headers = "secretvalue" }, "otlp_headers"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := config("http://127.0.0.1:1", "http://127.0.0.1:1")
			tc.edit(&cfg)
			err := run(context.Background(), cfg, env(), http.DefaultClient, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one naming %s", err, tc.want)
			}
			if strings.Contains(err.Error(), "secretvalue") {
				t.Fatal("the error prints a header value")
			}
		})
	}
}

func TestJSONProtocol(t *testing.T) {
	var c collector
	wp := fakeWoodpecker(t, pipeline(), nil)
	col := c.server(t)
	cfg := config(wp.URL, col.URL)
	cfg.Protocol = "http/json"
	if err := run(context.Background(), cfg, env(), http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(c.raw) != 1 {
		t.Fatalf("got %d exports", len(c.raw))
	}
	var doc struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					TraceID string `json:"traceId"`
					SpanID  string `json:"spanId"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(c.raw[0], &doc); err != nil {
		t.Fatal(err)
	}
	spans := doc.ResourceSpans[0].ScopeSpans[0].Spans
	key := ids.Key{Repo: "acme/app", Number: 42, Created: 1765000000}
	if len(spans) != 9 || spans[0].TraceID != key.Trace().String() || spans[0].SpanID != key.Root().String() {
		t.Errorf("JSON spans: %+v", spans)
	}
}

func TestTraceLink(t *testing.T) {
	var c collector
	wp := fakeWoodpecker(t, pipeline(), nil)
	col := c.server(t)
	cfg := config(wp.URL, col.URL)
	cfg.TraceLink = "https://signoz.example/trace/{trace_id}"
	var out bytes.Buffer
	if err := run(context.Background(), cfg, env(), http.DefaultClient, &out); err != nil {
		t.Fatal(err)
	}
	key := ids.Key{Repo: "acme/app", Number: 42, Created: 1765000000}
	if !strings.Contains(out.String(), "https://signoz.example/trace/"+key.Trace().String()) {
		t.Errorf("output %q has no trace link", out.String())
	}
}

// A log whose end marker reaches Woodpecker late is read again.
func TestLogSpanWaitsForLateLines(t *testing.T) {
	start := woodpecker.LogEntry{Line: 0, Data: []byte("asked the engine at 2025-12-06T05:46:50Z")}
	end := woodpecker.LogEntry{Line: 1, Data: []byte("container started at 2025-12-06T05:46:58Z")}
	lateLogs = map[int64][]woodpecker.LogEntry{22: {start, end}}
	defer func() { lateLogs = nil }()
	cfg := config("", "")
	cfg.LogSpans = `[{"name":"engine wait","start":"asked the engine at (?P<t>\\S+)","end":"container started at (?P<t>\\S+)","steps":["unit"]}]`
	var c collector
	wp := fakeWoodpecker(t, pipeline(), map[int64][]woodpecker.LogEntry{22: {start}})
	col := c.server(t)
	cfg.Server, cfg.Endpoint = wp.URL, col.URL
	if err := run(context.Background(), cfg, env(), http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, ok := byName(t, c.spans(t))["test/engine wait"]
	if !ok {
		t.Fatal("no engine wait span")
	}
	if s.Status.Code == tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("the span has status error (%s): the log was not read again", s.Status.Message)
	}
}
