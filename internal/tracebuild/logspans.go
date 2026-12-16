package tracebuild

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
	"github.com/Novosapiens/suchak/internal/otlp"
	"github.com/Novosapiens/suchak/internal/woodpecker"
)

// LogRule makes a span from two marker lines in a step's log. Each pattern
// must capture the line's time, RFC 3339, in a group named t.
type LogRule struct {
	Name  string `json:"name"`
	Start string `json:"start"`
	End   string `json:"end"`
	// Steps, when set, limits the rule to steps with these names.
	Steps []string `json:"steps,omitempty"`

	start, end *regexp.Regexp
}

// ParseLogRules reads the log_spans setting: a JSON list of rules.
func ParseLogRules(text string) ([]LogRule, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	var rules []LogRule
	if err := json.Unmarshal([]byte(text), &rules); err != nil {
		return nil, fmt.Errorf("log_spans: not a list of {name, start, end}: %w", err)
	}
	for i := range rules {
		r := &rules[i]
		if r.Name == "" || r.Start == "" || r.End == "" {
			return nil, fmt.Errorf("log_spans[%d]: name, start and end are all required", i)
		}
		var err error
		if r.start, err = compile(r.Start); err != nil {
			return nil, fmt.Errorf("log_spans %q start: %w", r.Name, err)
		}
		if r.end, err = compile(r.End); err != nil {
			return nil, fmt.Errorf("log_spans %q end: %w", r.Name, err)
		}
	}
	return rules, nil
}

func compile(pattern string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	if re.SubexpIndex("t") < 0 {
		return nil, fmt.Errorf("pattern %q has no (?P<t>...) group for the time", pattern)
	}
	return re, nil
}

// Complete reports whether the log holds both of the rule's markers.
func (r *LogRule) Complete(lines []string) bool {
	_, okStart := find(r.start, lines)
	_, okEnd := find(r.end, lines)
	return okStart && okEnd
}

// Applies reports whether the rule reads this step's log.
func (r *LogRule) Applies(step string) bool {
	if len(r.Steps) == 0 {
		return true
	}
	for _, s := range r.Steps {
		if s == step {
			return true
		}
	}
	return false
}

func find(re *regexp.Regexp, lines []string) (time.Time, bool) {
	i := re.SubexpIndex("t")
	for _, l := range lines {
		if m := re.FindStringSubmatch(l); m != nil {
			if t, err := time.Parse(time.RFC3339Nano, m[i]); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// LogLines splits a step's log entries into lines.
func LogLines(entries []woodpecker.LogEntry) []string {
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, strings.TrimRight(string(e.Data), "\r\n"))
	}
	return lines
}

// LogSpan makes the rule's span for one step, or reports false when the log
// holds neither marker. With one marker missing, the span runs to the step's
// end (or from its start) and has status error.
func LogSpan(key ids.Key, s StepSpan, r *LogRule, lines []string, common []otlp.Attr) (otlp.Span, bool) {
	start, okStart := find(r.start, lines)
	end, okEnd := find(r.end, lines)
	if !okStart && !okEnd {
		return otlp.Span{}, false
	}
	span := otlp.Span{
		TraceID:  key.Trace(),
		SpanID:   key.LogSpan(s.Workflow, s.Step.Name, r.Name),
		ParentID: s.SpanID,
		Name:     r.Name,
		Start:    start,
		End:      end,
		Attrs: append(append([]otlp.Attr(nil), common...),
			otlp.String("cicd.pipeline.task.name", s.Step.Name),
			otlp.String("woodpecker.workflow.name", s.Workflow),
		),
	}
	switch {
	case !okEnd:
		span.End = secs(s.Step.Finished)
		span.Error, span.Message = true, fmt.Sprintf("no line in the log matched the end marker %q", r.End)
	case !okStart:
		span.Start = secs(s.Step.Started)
		span.Error, span.Message = true, fmt.Sprintf("no line in the log matched the start marker %q", r.Start)
	}
	if span.End.Before(span.Start) {
		span.End = span.Start
	}
	return span, true
}
