// Package tracebuild turns a finished Woodpecker pipeline into spans.
package tracebuild

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
	"github.com/Novosapiens/suchak/internal/otlp"
	"github.com/Novosapiens/suchak/internal/woodpecker"
)

// Results, from OpenTelemetry's CI/CD conventions (cicd.pipeline.result and
// cicd.pipeline.task.run.result share these values).
const (
	ResultSuccess      = "success"
	ResultFailure      = "failure"
	ResultError        = "error"
	ResultTimeout      = "timeout"
	ResultCancellation = "cancellation"
)

// Input is what Build reads.
type Input struct {
	Repo     *woodpecker.Repo
	Pipeline *woodpecker.Pipeline
	// Self is the workflow suchak runs in. It is still running, so it gets no span.
	Self string
	// PipelineURL is the pipeline's page; a workflow or step page adds "/<pid>".
	PipelineURL string
	// Agent names an agent by id.
	Agent func(id int64) string
	// Now ends spans Woodpecker has not closed.
	Now time.Time
}

// StepSpan is a step that got a span, for reading its log afterwards.
type StepSpan struct {
	Workflow string
	Step     *woodpecker.Step
	// Part names the step in the id scheme: "step <name>" or "service <name>".
	Part   string
	SpanID ids.SpanID
}

// parts names each step of a workflow in the id scheme. A service has its own
// text, since it may share a name with a step; any other repeated name gets
// " #<pid>".
func parts(steps []*woodpecker.Step) map[*woodpecker.Step]string {
	out := make(map[*woodpecker.Step]string, len(steps))
	used := map[string]bool{}
	for _, s := range steps {
		part := "step " + s.Name
		if s.Type == "service" {
			part = "service " + s.Name
		}
		if used[part] {
			part = fmt.Sprintf("%s #%d", part, s.PID)
		}
		used[part] = true
		out[s] = part
	}
	return out
}

// Output is a whole trace.
type Output struct {
	Key   ids.Key
	Spans []otlp.Span
	Steps []StepSpan
	// Common holds the attributes every span carries.
	Common []otlp.Attr
	// Left lists workflows and steps that got no span, and why.
	Left []string
}

func secs(s int64) time.Time { return time.Unix(s, 0) }

// ran reports whether a workflow or step in this state ran and ended.
func ran(state string, started int64) bool {
	switch state {
	case woodpecker.StatusSuccess, woodpecker.StatusFailure, woodpecker.StatusKilled, woodpecker.StatusCanceled, woodpecker.StatusError:
		return started > 0
	}
	return false
}

// Result maps a Woodpecker state, exit code and error to a CI/CD result.
func Result(state string, exitCode int, errText string) string {
	switch state {
	case woodpecker.StatusSuccess:
		return ResultSuccess
	case woodpecker.StatusKilled, woodpecker.StatusCanceled:
		return ResultCancellation
	case woodpecker.StatusError:
		return ResultError
	case woodpecker.StatusFailure:
		// 124 is timeout(1)'s exit code; Woodpecker's own step timeout says so in the error.
		e := strings.ToLower(errText)
		if exitCode == 124 || strings.Contains(e, "timeout") || strings.Contains(e, "deadline exceeded") {
			return ResultTimeout
		}
		return ResultFailure
	}
	return ResultError
}

func isError(result string) bool {
	return result == ResultFailure || result == ResultError || result == ResultTimeout
}

// worst picks the result the pipeline as a whole reports.
func worst(results []string) string {
	for _, r := range []string{ResultFailure, ResultTimeout, ResultError, ResultCancellation} {
		for _, x := range results {
			if x == r {
				return r
			}
		}
	}
	return ResultSuccess
}

var changeRef = regexp.MustCompile(`^refs/(?:pull|pull-requests|merge-requests)/(\d+)/`)

// ChangeID is a pull request's number, from its ref.
func ChangeID(p *woodpecker.Pipeline) string {
	if !strings.HasPrefix(p.Event, "pull_request") {
		return ""
	}
	if m := changeRef.FindStringSubmatch(p.Ref); m != nil {
		return m[1]
	}
	return ""
}

func status(result, errText string) (bool, string) {
	if !isError(result) {
		return false, ""
	}
	if errText != "" {
		return true, errText
	}
	return true, result
}

// Build makes the trace for a pipeline.
func Build(in Input) Output {
	p := in.Pipeline
	key := ids.Key{Repo: in.Repo.FullName, Number: p.Number, Created: p.Created}
	trace := key.Trace()
	root := key.Root()
	out := Output{Key: key}

	common := []otlp.Attr{
		otlp.String("cicd.pipeline.name", p.Event),
		otlp.String("cicd.pipeline.run.id", strconv.FormatInt(p.Number, 10)),
		otlp.String("cicd.pipeline.run.url.full", in.PipelineURL),
		otlp.String("vcs.ref.head.revision", p.Commit),
		otlp.String("vcs.repository.name", in.Repo.Name),
		otlp.String("vcs.owner.name", in.Repo.Owner),
		otlp.String("vcs.repository.url.full", in.Repo.ForgeURL),
	}
	if p.Branch != "" {
		common = append(common, otlp.String("vcs.ref.head.name", p.Branch))
	}
	if id := ChangeID(p); id != "" {
		common = append(common, otlp.String("vcs.change.id", id))
	}
	out.Common = common
	with := func(extra ...otlp.Attr) []otlp.Attr {
		a := make([]otlp.Attr, 0, len(common)+len(extra))
		return append(append(a, common...), extra...)
	}
	end := func(finished int64) time.Time {
		if finished > 0 {
			return secs(finished)
		}
		return in.Now
	}

	var results []string
	last := secs(p.Created)
	for _, w := range p.Workflows {
		if w.Name == in.Self {
			continue
		}
		if !ran(w.State, w.Started) {
			out.Left = append(out.Left, fmt.Sprintf("workflow %s: %s", w.Name, w.State))
			continue
		}
		wResult := Result(w.State, 0, w.Error)
		results = append(results, wResult)
		worker := ""
		if in.Agent != nil && w.AgentID > 0 {
			worker = in.Agent(w.AgentID)
		}
		task := []otlp.Attr{
			otlp.String("cicd.pipeline.task.name", w.Name),
			otlp.String("cicd.pipeline.task.run.id", strconv.FormatInt(w.ID, 10)),
			otlp.String("cicd.pipeline.task.run.url.full", fmt.Sprintf("%s/%d", in.PipelineURL, w.PID)),
		}
		if worker != "" {
			task = append(task, otlp.String("cicd.worker.name", worker))
		}
		if w.AgentID > 0 {
			task = append(task, otlp.String("cicd.worker.id", strconv.FormatInt(w.AgentID, 10)))
		}

		if w.Started > p.Created {
			q := with(otlp.String("cicd.pipeline.run.state", "pending"), otlp.String("cicd.pipeline.task.name", w.Name))
			if worker != "" {
				q = append(q, otlp.String("cicd.worker.name", worker))
			}
			out.Spans = append(out.Spans, otlp.Span{
				TraceID: trace, SpanID: key.Queued(w.Name), ParentID: root,
				Name:  "queued " + w.Name,
				Start: secs(p.Created), End: secs(w.Started),
				Attrs: q,
			})
		}

		wEnd := end(w.Finished)
		if wEnd.After(last) {
			last = wEnd
		}
		wSpan := key.Workflow(w.Name)
		isErr, msg := status(wResult, w.Error)
		out.Spans = append(out.Spans, otlp.Span{
			TraceID: trace, SpanID: wSpan, ParentID: root,
			Name:  w.Name,
			Start: secs(w.Started), End: wEnd,
			Attrs: with(append(task, otlp.String("cicd.pipeline.task.run.result", wResult))...),
			Error: isErr, Message: msg,
		})

		names := parts(w.Children)
		for _, s := range w.Children {
			if !ran(s.State, s.Started) {
				out.Left = append(out.Left, fmt.Sprintf("step %s/%s: %s", w.Name, s.Name, s.State))
				continue
			}
			sResult := Result(s.State, s.ExitCode, s.Error)
			attrs := with(
				otlp.String("cicd.pipeline.task.name", s.Name),
				otlp.String("cicd.pipeline.task.run.id", strconv.FormatInt(s.ID, 10)),
				otlp.String("cicd.pipeline.task.run.url.full", fmt.Sprintf("%s/%d", in.PipelineURL, s.PID)),
				otlp.String("cicd.pipeline.task.run.result", sResult),
				otlp.Int("woodpecker.step.exit_code", int64(s.ExitCode)),
				otlp.String("woodpecker.step.type", s.Type),
				otlp.String("woodpecker.workflow.name", w.Name),
			)
			if worker != "" {
				attrs = append(attrs, otlp.String("cicd.worker.name", worker))
			}
			sSpan := key.Part(w.Name, names[s])
			isErr, msg := status(sResult, s.Error)
			out.Spans = append(out.Spans, otlp.Span{
				TraceID: trace, SpanID: sSpan, ParentID: wSpan,
				Name:  s.Name,
				Start: secs(s.Started), End: end(s.Finished),
				Attrs: attrs,
				Error: isErr, Message: msg,
			})
			out.Steps = append(out.Steps, StepSpan{Workflow: w.Name, Step: s, Part: names[s], SpanID: sSpan})
		}
	}

	result := worst(results)
	isErr, msg := status(result, "")
	out.Spans = append([]otlp.Span{{
		TraceID: trace, SpanID: root,
		Name:  fmt.Sprintf("%s #%d", in.Repo.FullName, p.Number),
		Start: secs(p.Created), End: last,
		Attrs: with(otlp.String("cicd.pipeline.result", result)),
		Error: isErr, Message: msg,
	}}, out.Spans...)
	return out
}
