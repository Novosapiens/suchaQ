// Package ids works out suchaq's trace and span ids.
//
// The ids are not random: each is the start of a SHA-256 of a fixed text, so a
// step can compute its workflow's span id (and hang its own spans under it)
// before suchaq has sent anything. The scheme is part of suchaq's public
// contract: changing it is a breaking release.
//
//	key        = "woodpecker <owner/repo> <pipeline number> <pipeline created, unix seconds>"
//	trace id   = sha256(key + " trace")[0:32]
//	root span  = sha256(key + " root")[0:16]
//	workflow   = sha256(key + " workflow <workflow>")[0:16]
//	queued     = sha256(key + " workflow <workflow> queued")[0:16]
//	step       = sha256(key + " workflow <workflow> step <step>")[0:16]
//	service    = sha256(key + " workflow <workflow> service <service>")[0:16]
//	log span   = sha256(key + " workflow <workflow> step <step> log <name>")[0:16]
//
// A service may share its name with a step, so services have their own text.
// If two steps of one workflow still share a name and type, the later ones
// (by pid) add " #<pid>" to the name. A log span in a service's log uses
// "service <service>" in place of "step <step>".
//
// The [0:n] ranges count hex characters.
package ids

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// TraceID is a 16-byte OpenTelemetry trace id.
type TraceID [16]byte

// SpanID is an 8-byte OpenTelemetry span id.
type SpanID [8]byte

func (t TraceID) String() string { return hex.EncodeToString(t[:]) }
func (s SpanID) String() string  { return hex.EncodeToString(s[:]) }

// IsZero reports whether s is the empty span id (no parent).
func (s SpanID) IsZero() bool { return s == SpanID{} }

// Key names one pipeline run.
type Key struct {
	Repo    string // owner/name
	Number  int64  // pipeline number
	Created int64  // pipeline creation time, unix seconds
}

func (k Key) text() string {
	return fmt.Sprintf("woodpecker %s %d %d", k.Repo, k.Number, k.Created)
}

func sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// The first 32 hex characters of a SHA-256 are its first 16 bytes, and the
// first 16 hex characters its first 8 bytes.
func (k Key) span(suffix string) SpanID {
	h := sum(k.text() + suffix)
	var s SpanID
	copy(s[:], h[:8])
	return s
}

// Trace is the pipeline's trace id.
func (k Key) Trace() TraceID {
	h := sum(k.text() + " trace")
	var t TraceID
	copy(t[:], h[:16])
	return t
}

// Root is the pipeline's root span id.
func (k Key) Root() SpanID { return k.span(" root") }

// Workflow is a workflow's span id.
func (k Key) Workflow(workflow string) SpanID { return k.span(" workflow " + workflow) }

// Queued is the id of the span for a workflow's wait for an agent.
func (k Key) Queued(workflow string) SpanID { return k.span(" workflow " + workflow + " queued") }

// Step is a step's span id.
func (k Key) Step(workflow, step string) SpanID { return k.Part(workflow, "step "+step) }

// Service is a service's span id.
func (k Key) Service(workflow, service string) SpanID {
	return k.Part(workflow, "service "+service)
}

// Part is the span id of a workflow's part: "step <name>" or "service <name>".
func (k Key) Part(workflow, part string) SpanID { return k.span(" workflow " + workflow + " " + part) }

// LogSpan is the id of a span read from the log of a workflow's part.
func (k Key) LogSpan(workflow, part, name string) SpanID {
	return k.span(" workflow " + workflow + " " + part + " log " + name)
}

// Traceparent formats a W3C traceparent header value, sampled.
func Traceparent(t TraceID, s SpanID) string {
	return "00-" + t.String() + "-" + s.String() + "-01"
}
