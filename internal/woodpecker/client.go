// Package woodpecker is the small part of Woodpecker's REST API that suchak reads.
//
// The types mirror go.woodpecker-ci.org/woodpecker/v3/woodpecker-go, holding
// only the fields suchak uses, so the plugin does not pull in Woodpecker's
// whole module.
package woodpecker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Pipeline states, as Woodpecker reports them.
const (
	StatusSkipped  = "skipped"
	StatusPending  = "pending"
	StatusRunning  = "running"
	StatusSuccess  = "success"
	StatusFailure  = "failure"
	StatusKilled   = "killed"
	StatusCanceled = "canceled" // Woodpecker's development version, in place of killed
	StatusError    = "error"
	StatusBlocked  = "blocked"
	StatusDeclined = "declined"
)

type Repo struct {
	ID       int64  `json:"id"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	FullName string `json:"full_name"`
	ForgeURL string `json:"forge_url"`
}

type Pipeline struct {
	ID        int64       `json:"id"`
	Number    int64       `json:"number"`
	Event     string      `json:"event"`
	Status    string      `json:"status"`
	Created   int64       `json:"created"`
	Started   int64       `json:"started"`
	Finished  int64       `json:"finished"`
	Commit    string      `json:"commit"`
	Branch    string      `json:"branch"`
	Ref       string      `json:"ref"`
	ForgeURL  string      `json:"forge_url"`
	Workflows []*Workflow `json:"workflows"`
}

type Workflow struct {
	ID       int64   `json:"id"`
	PID      int     `json:"pid"`
	Name     string  `json:"name"`
	State    string  `json:"state"`
	Error    string  `json:"error"`
	Started  int64   `json:"started"`
	Finished int64   `json:"finished"`
	AgentID  int64   `json:"agent_id"`
	Platform string  `json:"platform"`
	Children []*Step `json:"children"`
}

type Step struct {
	ID       int64  `json:"id"`
	PID      int    `json:"pid"`
	PPID     int    `json:"ppid"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
	Started  int64  `json:"started"`
	Finished int64  `json:"finished"`
	Type     string `json:"type"`
}

type LogEntry struct {
	Line int    `json:"line"`
	Time int64  `json:"time"`
	Data []byte `json:"data"` // base64 in JSON
}

type Agent struct {
	ID           int64             `json:"id"`
	Name         string            `json:"name"`
	CustomLabels map[string]string `json:"custom_labels"`
}

// Client reads Woodpecker's API with a personal access token.
type Client struct {
	Server string
	Token  string
	HTTP   *http.Client
}

// APIError is a non-2xx answer from Woodpecker.
type APIError struct {
	Code int
	Path string
	Body string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("woodpecker API %s: HTTP %d: %s", e.Path, e.Code, e.Body)
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.Server, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &APIError{Code: resp.StatusCode, Path: path, Body: strings.TrimSpace(string(b))}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// LookupRepo finds a repo by its owner/name.
func (c *Client) LookupRepo(ctx context.Context, fullName string) (*Repo, error) {
	var r Repo
	// The full name keeps its slash: the route is /api/repos/lookup/*.
	parts := strings.Split(fullName, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return &r, c.get(ctx, "/api/repos/lookup/"+strings.Join(parts, "/"), &r)
}

// Pipeline reads one pipeline with its workflows and steps.
func (c *Client) Pipeline(ctx context.Context, repoID, number int64) (*Pipeline, error) {
	var p Pipeline
	return &p, c.get(ctx, fmt.Sprintf("/api/repos/%d/pipelines/%d", repoID, number), &p)
}

// StepLogs reads one step's log.
func (c *Client) StepLogs(ctx context.Context, repoID, number, stepID int64) ([]LogEntry, error) {
	var l []LogEntry
	return l, c.get(ctx, fmt.Sprintf("/api/repos/%d/logs/%d/%d", repoID, number, stepID), &l)
}

// Agent reads one agent. Woodpecker lets only admins do this.
func (c *Client) Agent(ctx context.Context, id int64) (*Agent, error) {
	var a Agent
	return &a, c.get(ctx, fmt.Sprintf("/api/agents/%d", id), &a)
}
