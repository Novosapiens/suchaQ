// Package otlp encodes spans as an OTLP/HTTP trace export and sends them.
//
// suchak builds finished spans with ids it chose itself and times it read from
// Woodpecker, so it writes OTLP messages directly rather than going through
// the OpenTelemetry SDK's tracer, which picks its own ids and clock.
package otlp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Novosapiens/suchak/internal/ids"
	collectorpb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// Protocols suchak can send with.
const (
	ProtocolProtobuf = "http/protobuf"
	ProtocolJSON     = "http/json"
)

// Attr is one span or resource attribute. Value is a string, int64 or bool.
type Attr struct {
	Key   string
	Value any
}

func String(k, v string) Attr    { return Attr{k, v} }
func Int(k string, v int64) Attr { return Attr{k, v} }
func Bool(k string, v bool) Attr { return Attr{k, v} }

// Span is one finished span.
type Span struct {
	TraceID  ids.TraceID
	SpanID   ids.SpanID
	ParentID ids.SpanID // zero for a root span
	Name     string
	Start    time.Time
	End      time.Time
	Attrs    []Attr
	Error    bool   // status error
	Message  string // status message, with Error
}

// Batch is everything one export sends.
type Batch struct {
	Resource []Attr
	Scope    string
	Version  string
	Spans    []Span
}

func anyValue(v any) *commonpb.AnyValue {
	switch x := v.(type) {
	case string:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: x}}
	case int64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: x}}
	case int:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(x)}}
	case bool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: x}}
	default:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprint(x)}}
	}
}

func keyValues(attrs []Attr) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, &commonpb.KeyValue{Key: a.Key, Value: anyValue(a.Value)})
	}
	return out
}

func unixNano(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

// Proto builds the OTLP export request.
func (b *Batch) Proto() *collectorpb.ExportTraceServiceRequest {
	spans := make([]*tracepb.Span, 0, len(b.Spans))
	for _, s := range b.Spans {
		ps := &tracepb.Span{
			TraceId:           append([]byte(nil), s.TraceID[:]...),
			SpanId:            append([]byte(nil), s.SpanID[:]...),
			Name:              s.Name,
			Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
			StartTimeUnixNano: unixNano(s.Start),
			EndTimeUnixNano:   unixNano(s.End),
			Attributes:        keyValues(s.Attrs),
			Status:            &tracepb.Status{},
		}
		if !s.ParentID.IsZero() {
			ps.ParentSpanId = append([]byte(nil), s.ParentID[:]...)
		}
		if s.Error {
			ps.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: s.Message}
		}
		spans = append(spans, ps)
	}
	return &collectorpb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: keyValues(b.Resource)},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: b.Scope, Version: b.Version},
				Spans: spans,
			}},
		}},
	}
}

// OTLP/JSON differs from protobuf's own JSON mapping: ids are hex, not base64.
// So the JSON form is written by hand.

type jsonValue struct {
	StringValue *string `json:"stringValue,omitempty"`
	IntValue    *string `json:"intValue,omitempty"` // int64 is a string in OTLP/JSON
	BoolValue   *bool   `json:"boolValue,omitempty"`
}

type jsonKV struct {
	Key   string    `json:"key"`
	Value jsonValue `json:"value"`
}

type jsonStatus struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type jsonSpan struct {
	TraceID           string     `json:"traceId"`
	SpanID            string     `json:"spanId"`
	ParentSpanID      string     `json:"parentSpanId,omitempty"`
	Name              string     `json:"name"`
	Kind              int        `json:"kind"`
	StartTimeUnixNano string     `json:"startTimeUnixNano"`
	EndTimeUnixNano   string     `json:"endTimeUnixNano"`
	Attributes        []jsonKV   `json:"attributes"`
	Status            jsonStatus `json:"status"`
}

func jsonKVs(attrs []Attr) []jsonKV {
	out := make([]jsonKV, 0, len(attrs))
	for _, a := range attrs {
		var v jsonValue
		switch x := a.Value.(type) {
		case int64:
			s := strconv.FormatInt(x, 10)
			v.IntValue = &s
		case int:
			s := strconv.Itoa(x)
			v.IntValue = &s
		case bool:
			v.BoolValue = &x
		default:
			s := fmt.Sprint(x)
			v.StringValue = &s
		}
		out = append(out, jsonKV{Key: a.Key, Value: v})
	}
	return out
}

// JSON builds the OTLP/JSON export request.
func (b *Batch) JSON() ([]byte, error) {
	spans := make([]jsonSpan, 0, len(b.Spans))
	for _, s := range b.Spans {
		js := jsonSpan{
			TraceID:           s.TraceID.String(),
			SpanID:            s.SpanID.String(),
			Name:              s.Name,
			Kind:              int(tracepb.Span_SPAN_KIND_INTERNAL),
			StartTimeUnixNano: strconv.FormatUint(unixNano(s.Start), 10),
			EndTimeUnixNano:   strconv.FormatUint(unixNano(s.End), 10),
			Attributes:        jsonKVs(s.Attrs),
		}
		if !s.ParentID.IsZero() {
			js.ParentSpanID = s.ParentID.String()
		}
		if s.Error {
			js.Status = jsonStatus{Code: int(tracepb.Status_STATUS_CODE_ERROR), Message: s.Message}
		}
		spans = append(spans, js)
	}
	doc := map[string]any{
		"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": jsonKVs(b.Resource)},
			"scopeSpans": []any{map[string]any{
				"scope": map[string]any{"name": b.Scope, "version": b.Version},
				"spans": spans,
			}},
		}},
	}
	return json.Marshal(doc)
}

// Exporter sends batches to one collector.
type Exporter struct {
	URL      string // full traces URL, ending in /v1/traces
	Headers  map[string]string
	Protocol string
	HTTP     *http.Client
}

// Send posts the batch. Any error means the collector did not take it.
func (e *Exporter) Send(ctx context.Context, b *Batch) error {
	var body []byte
	var ctype string
	var err error
	switch e.Protocol {
	case ProtocolJSON:
		body, err = b.JSON()
		ctype = "application/json"
	default:
		body, err = proto.Marshal(b.Proto())
		ctype = "application/x-protobuf"
	}
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range e.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", ctype)
	hc := e.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
