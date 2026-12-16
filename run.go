package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
	"github.com/Novosapiens/suchak/internal/otlp"
	"github.com/Novosapiens/suchak/internal/tracebuild"
	"github.com/Novosapiens/suchak/internal/woodpecker"
)

// Config is the plugin's settings, after defaults.
type Config struct {
	Endpoint       string // OTLP/HTTP base address; /v1/traces is added
	TracesEndpoint string // full traces URL, used as given (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT)
	Headers        string // k=v,k=v
	Protocol       string
	ServiceName    string
	Server         string // Woodpecker's API address
	Token          string
	TraceLink      string
	LogSpans       string
	SendSeconds    int
}

// Env is the run facts Woodpecker gives every step.
type Env struct {
	Repo        string // CI_REPO, owner/name
	Number      int64  // CI_PIPELINE_NUMBER
	Created     int64  // CI_PIPELINE_CREATED
	Workflow    string // CI_WORKFLOW_NAME
	Step        string // CI_STEP_NAME
	PipelineURL string // CI_PIPELINE_URL
}

func envFromOS() Env {
	num, _ := strconv.ParseInt(os.Getenv("CI_PIPELINE_NUMBER"), 10, 64)
	created, _ := strconv.ParseInt(os.Getenv("CI_PIPELINE_CREATED"), 10, 64)
	return Env{
		Repo:        os.Getenv("CI_REPO"),
		Number:      num,
		Created:     created,
		Workflow:    os.Getenv("CI_WORKFLOW_NAME"),
		Step:        os.Getenv("CI_STEP_NAME"),
		PipelineURL: os.Getenv("CI_PIPELINE_URL"),
	}
}

// parseHeaders reads OTEL_EXPORTER_OTLP_HEADERS' format: k=v pairs split by
// commas, values URL-encoded.
func parseHeaders(text string) (map[string]string, error) {
	h := map[string]string{}
	for _, part := range strings.Split(text, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			// Never echo the pair: it is likely a secret.
			return nil, errors.New("otlp_headers: each header must be key=value, split by commas")
		}
		if dv, err := url.QueryUnescape(strings.TrimSpace(v)); err == nil {
			v = dv
		}
		h[k] = strings.TrimSpace(v)
	}
	return h, nil
}

func tracesURL(cfg Config) (string, error) {
	raw := cfg.TracesEndpoint
	setting := "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	if cfg.Endpoint != "" {
		raw = strings.TrimRight(cfg.Endpoint, "/") + "/v1/traces"
		setting = "otlp_endpoint"
	}
	if raw == "" {
		return "", errors.New("otlp_endpoint is not set: give the collector's OTLP/HTTP address, such as https://collector.example:4318")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s is not an http(s) address: %q", setting, raw)
	}
	return u.String(), nil
}

// prepared is a checked configuration, ready to run.
type prepared struct {
	exporter *otlp.Exporter
	client   *woodpecker.Client
	rules    []tracebuild.LogRule
	timeout  time.Duration
	logWait  time.Duration
}

// allMarkers reports whether the log holds both markers of every rule.
func allMarkers(rules []*tracebuild.LogRule, lines []string) bool {
	for _, r := range rules {
		if !r.Complete(lines) {
			return false
		}
	}
	return true
}

// logWait is how long suchak waits for a log's last lines to arrive.
var logWait = 2 * time.Second

// prepare checks every setting before anything is read or sent.
func prepare(cfg Config, env Env, hc *http.Client) (*prepared, error) {
	if cfg.Token == "" {
		return nil, errors.New("woodpecker_token is not set: give an API token that can read this repo's pipelines, from a secret")
	}
	if cfg.Server == "" {
		return nil, errors.New("woodpecker_server is not set and CI_SYSTEM_URL is empty")
	}
	if env.Repo == "" || env.Number == 0 {
		return nil, errors.New("CI_REPO or CI_PIPELINE_NUMBER is empty: suchak must run as a Woodpecker step")
	}
	traces, err := tracesURL(cfg)
	if err != nil {
		return nil, err
	}
	switch cfg.Protocol {
	case "", otlp.ProtocolProtobuf, otlp.ProtocolJSON:
	default:
		return nil, fmt.Errorf("otlp_protocol %q is not supported: use %s or %s", cfg.Protocol, otlp.ProtocolProtobuf, otlp.ProtocolJSON)
	}
	headers, err := parseHeaders(cfg.Headers)
	if err != nil {
		return nil, err
	}
	rules, err := tracebuild.ParseLogRules(cfg.LogSpans)
	if err != nil {
		return nil, err
	}
	if cfg.SendSeconds <= 0 {
		return nil, fmt.Errorf("send_seconds must be above 0, not %d", cfg.SendSeconds)
	}
	return &prepared{
		exporter: &otlp.Exporter{URL: traces, Headers: headers, Protocol: cfg.Protocol, HTTP: hc},
		client:   &woodpecker.Client{Server: cfg.Server, Token: cfg.Token, HTTP: hc},
		rules:    rules,
		timeout:  time.Duration(cfg.SendSeconds) * time.Second,
		logWait:  logWait,
	}, nil
}

// run reads the finished pipeline and sends its trace. It fails only on a
// wrong setting or an unreadable pipeline; a collector that does not answer
// is reported and the step still passes.
func run(ctx context.Context, cfg Config, env Env, hc *http.Client, out io.Writer) error {
	p, err := prepare(cfg, env, hc)
	if err != nil {
		return err
	}

	repo, err := p.client.LookupRepo(ctx, env.Repo)
	if err != nil {
		return fmt.Errorf("reading repo %s: %w", env.Repo, err)
	}
	pipeline, err := p.client.Pipeline(ctx, repo.ID, env.Number)
	if err != nil {
		return fmt.Errorf("reading pipeline %d: %w", env.Number, err)
	}
	pipelineURL := env.PipelineURL
	if pipelineURL == "" {
		pipelineURL = fmt.Sprintf("%s/repos/%d/pipeline/%d", strings.TrimRight(cfg.Server, "/"), repo.ID, pipeline.Number)
	}

	agents := map[int64]string{}
	agentName := func(id int64) string {
		if n, ok := agents[id]; ok {
			return n
		}
		n := fmt.Sprintf("agent-%d", id)
		// Only admins may read agents; anyone else gets the id.
		if a, err := p.client.Agent(ctx, id); err == nil && a.Name != "" {
			n = a.Name
		}
		agents[id] = n
		return n
	}

	built := tracebuild.Build(tracebuild.Input{
		Repo:        repo,
		Pipeline:    pipeline,
		Self:        env.Workflow,
		PipelineURL: pipelineURL,
		Agent:       agentName,
		Now:         time.Now(),
	})

	spans := built.Spans
	if len(p.rules) > 0 {
		// Woodpecker's agents send log lines in batches, up to a second after
		// they are written, so a step that has just ended may not have its last
		// lines stored yet. When a log lacks a marker, suchak waits once and
		// reads it again.
		waited := false
		readLines := func(s tracebuild.StepSpan) ([]string, error) {
			entries, err := p.client.StepLogs(ctx, repo.ID, pipeline.Number, s.Step.ID)
			return tracebuild.LogLines(entries), err
		}
		for _, s := range built.Steps {
			var rules []*tracebuild.LogRule
			for i := range p.rules {
				if p.rules[i].Applies(s.Step.Name) {
					rules = append(rules, &p.rules[i])
				}
			}
			if len(rules) == 0 {
				continue
			}
			lines, err := readLines(s)
			if err == nil && !waited && !allMarkers(rules, lines) {
				waited = true
				select {
				case <-time.After(p.logWait):
				case <-ctx.Done():
				}
				lines, err = readLines(s)
			}
			if err != nil {
				_, _ = fmt.Fprintf(out, "suchak: could not read the log of %s/%s, so it has no log spans: %v\n", s.Workflow, s.Step.Name, err)
				continue
			}
			for _, r := range rules {
				if span, ok := tracebuild.LogSpan(built.Key, s, r, lines, built.Common); ok {
					spans = append(spans, span)
				}
			}
		}
	}

	batch := &otlp.Batch{
		Resource: []otlp.Attr{
			otlp.String("service.name", cfg.ServiceName),
			otlp.String("cicd.pipeline.name", pipeline.Event),
		},
		Scope:   "github.com/Novosapiens/suchak",
		Version: version,
		Spans:   spans,
	}

	sendCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	if err := p.exporter.Send(sendCtx, batch); err != nil {
		_, _ = fmt.Fprintf(out, "suchak: the collector at %s did not take the trace (%v); the pipeline is not failed for this\n", p.exporter.URL, err)
		return nil
	}

	trace := built.Key.Trace().String()
	_, _ = fmt.Fprintf(out, "suchak: sent %d spans for %s #%d\n", len(spans), repo.FullName, pipeline.Number)
	if cfg.TraceLink != "" {
		_, _ = fmt.Fprintf(out, "trace: %s\n", strings.ReplaceAll(cfg.TraceLink, "{trace_id}", trace))
	} else {
		_, _ = fmt.Fprintf(out, "trace id: %s\n", trace)
	}
	return nil
}

// traceparent prints the TRACEPARENT a step hangs its own spans under: its
// workflow's span, or with step set, its own step's span.
func traceparent(env Env, step bool, out io.Writer) error {
	if env.Repo == "" || env.Number == 0 || env.Created == 0 || env.Workflow == "" {
		return errors.New("traceparent needs CI_REPO, CI_PIPELINE_NUMBER, CI_PIPELINE_CREATED and CI_WORKFLOW_NAME: run it inside a Woodpecker step")
	}
	key := ids.Key{Repo: env.Repo, Number: env.Number, Created: env.Created}
	span := key.Workflow(env.Workflow)
	if step {
		if env.Step == "" {
			return errors.New("traceparent --step needs CI_STEP_NAME")
		}
		span = key.Step(env.Workflow, env.Step)
	}
	_, err := fmt.Fprintln(out, ids.Traceparent(key.Trace(), span))
	return err
}
