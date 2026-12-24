package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSigNozCommands(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"data": {"id": "abc"}}`))
		case r.URL.Path == "/api/v2/dashboards" || r.URL.Path == "/api/v3/rules":
			_, _ = w.Write([]byte(`{"data": {"total": 0}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	cfg := SigNozConfig{URL: s.URL, APIKey: "k", Title: "Woodpecker CI", ServiceName: "woodpecker", SlowSteps: `{"limit_seconds": 60}`}
	for command, want := range map[string]string{
		"signoz dashboard":  "suchaq: added SigNoz's dashboard \"Woodpecker CI\": " + s.URL + "/dashboard/abc\n",
		" signoz  alerts\n": "suchaq: SigNoz's slow-step alert rules: 2 added, 0 updated, 0 deleted\n",
	} {
		var out bytes.Buffer
		if err := runSigNoz(context.Background(), command, cfg, nil, &out); err != nil || out.String() != want {
			t.Errorf("%q printed %q, error %v; want %q", command, out.String(), err, want)
		}
	}
	for command, change := range map[string]func(*SigNozConfig){
		"signoz":           func(*SigNozConfig) {},
		"signoz dashboard": func(c *SigNozConfig) { c.ServiceName = "" },
		"signoz alerts":    func(c *SigNozConfig) { c.SlowSteps = "" },
	} {
		bad := cfg
		change(&bad)
		var out bytes.Buffer
		err := runSigNoz(context.Background(), command, bad, nil, &out)
		if err == nil || strings.TrimSpace(out.String()) != "" {
			t.Errorf("%q with a wrong setting: error %v, printed %q", command, err, out.String())
		}
	}
}
