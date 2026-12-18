package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Novosapiens/suchaq/internal/woodpecker"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

// realFile is one file recorded by testdata/real/record.
type realFile struct {
	Server    string                 `json:"server"`
	Repo      *woodpecker.Repo       `json:"repo"`
	Pipelines []*woodpecker.Pipeline `json:"pipelines"`
}

// endedStates are the states of workflows and steps that ran and ended.
var endedStates = map[string]bool{"success": true, "failure": true, "killed": true, "canceled": true, "error": true}

// TestReplayRealPipelines runs suchaq against real pipelines recorded from
// public Woodpecker servers (Woodpecker's own CI and Codeberg's), served by a
// fake API, and checks each trace against the pipeline's own record.
func TestReplayRealPipelines(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("testdata", "real", "*.json"))
	if len(files) == 0 {
		t.Skip("no recorded pipelines")
	}
	total := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var rf realFile
		if err := json.Unmarshal(b, &rf); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, p := range rf.Pipelines {
			total++
			t.Run(fmt.Sprintf("%s#%d", rf.Repo.FullName, p.Number), func(t *testing.T) {
				replay(t, rf.Repo, p)
			})
		}
	}
	t.Logf("replayed %d real pipelines", total)
}

func replay(t *testing.T, repo *woodpecker.Repo, p *woodpecker.Pipeline) {
	mux := http.NewServeMux()
	send := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /api/repos/lookup/"+repo.FullName, func(w http.ResponseWriter, _ *http.Request) { send(w, repo) })
	mux.HandleFunc(fmt.Sprintf("GET /api/repos/%d/pipelines/%d", repo.ID, p.Number), func(w http.ResponseWriter, _ *http.Request) { send(w, p) })
	mux.HandleFunc("GET /api/agents/{id}", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "forbidden", http.StatusForbidden) })
	wp := httptest.NewServer(mux)
	defer wp.Close()
	var c collector
	col := c.server(t)

	cfg := config(wp.URL, col.URL)
	e := Env{Repo: repo.FullName, Number: p.Number, Created: p.Created, PipelineURL: "https://ci.example/p"}
	if err := run(context.Background(), cfg, e, http.DefaultClient, io.Discard); err != nil {
		t.Fatal(err)
	}
	spans := c.spans(t)

	// What the record says suchaq should send: a root, and for each workflow
	// that ran, its span, a queued span if it waited, and a span per step that ran.
	want := 1
	wantResult := "success"
	for _, w := range p.Workflows {
		if !endedStates[w.State] || w.Started == 0 {
			continue
		}
		want++
		if w.Started > p.Created {
			want++
		}
		if w.State != "success" && wantResult == "success" {
			wantResult = "not success"
		}
		for _, s := range w.Children {
			if endedStates[s.State] && s.Started > 0 {
				want++
			}
		}
	}
	if len(spans) != want {
		t.Errorf("got %d spans, the record has %d", len(spans), want)
	}

	byID := map[string]*tracepb.Span{}
	var roots []*tracepb.Span
	for _, s := range spans {
		id := hexOf(s.SpanId)
		if prev, dup := byID[id]; dup {
			t.Errorf("spans %q and %q share id %s", prev.Name, s.Name, id)
		}
		byID[id] = s
		if len(s.ParentSpanId) == 0 {
			roots = append(roots, s)
		}
		if s.EndTimeUnixNano < s.StartTimeUnixNano {
			t.Errorf("span %q ends before it starts", s.Name)
		}
		if hexOf(s.TraceId) != hexOf(spans[0].TraceId) {
			t.Errorf("span %q is in another trace", s.Name)
		}
	}
	if len(roots) != 1 {
		t.Fatalf("got %d root spans, want 1", len(roots))
	}
	for _, s := range spans {
		if len(s.ParentSpanId) > 0 && byID[hexOf(s.ParentSpanId)] == nil {
			t.Errorf("span %q has a parent that was not sent", s.Name)
		}
	}
	got := attrs(roots[0])["cicd.pipeline.result"]
	if (wantResult == "success") != (got == "success") {
		t.Errorf("root result %q, but the record's workflows say %s", got, wantResult)
	}
	for _, s := range spans {
		a := attrs(s)
		if r := a["cicd.pipeline.task.run.result"]; r != "" {
			isErr := s.Status.Code == tracepb.Status_STATUS_CODE_ERROR
			if isErr != (r == "failure" || r == "error" || r == "timeout") {
				t.Errorf("span %q: result %s but status error is %v", s.Name, r, isErr)
			}
		}
	}
}
