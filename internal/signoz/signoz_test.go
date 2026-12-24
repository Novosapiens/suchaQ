package signoz

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const key = "sz-secret-key"

type object = map[string]any

// fake is a SigNoz server holding dashboards and rules. old picks the
// generation of its API; uuid makes it name dashboards as older versions did.
type fake struct {
	old, uuid  bool
	dashboards []object
	rules      []object
	writes     []string
	next       int
	fail       int // answer every request with this HTTP status
}

func (f *fake) serve(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, code int, data any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code != http.StatusNoContent {
			_ = json.NewEncoder(w).Encode(object{"status": "success", "data": data})
		}
	}
	page := func(r *http.Request, all []object) []object {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		if limit == 0 {
			t.Errorf("%s has no limit", r.URL)
		}
		return all[min(offset, len(all)):min(offset+limit, len(all))]
	}
	// crud adds the routes that write one kind of thing.
	crud := func(path string, items *[]object, wrap func(id string, body object) object) {
		find := func(r *http.Request) int {
			return slices.IndexFunc(*items, func(o object) bool { return idOf(o) == r.PathValue("id") })
		}
		body := func(r *http.Request) object {
			var b object
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Errorf("%s %s: bad body: %v", r.Method, r.URL, err)
			}
			return b
		}
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			f.next++
			o := wrap(fmt.Sprintf("new-%d", f.next), body(r))
			*items = append(*items, o)
			answer(w, http.StatusCreated, o)
		})
		mux.HandleFunc("PUT "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			i := find(r)
			if i < 0 {
				http.Error(w, "no such id", http.StatusNotFound)
				return
			}
			(*items)[i] = wrap(r.PathValue("id"), body(r))
			answer(w, http.StatusNoContent, nil)
		})
		mux.HandleFunc("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			*items = slices.Delete(*items, find(r), find(r)+1)
			answer(w, http.StatusNoContent, nil)
		})
	}
	rule := func(id string, b object) object { b["id"] = id; return b }
	if f.old {
		mux.HandleFunc("GET /api/v1/dashboards", func(w http.ResponseWriter, r *http.Request) { answer(w, 200, f.dashboards) })
		mux.HandleFunc("GET /api/v1/rules", func(w http.ResponseWriter, r *http.Request) { answer(w, 200, object{"rules": f.rules}) })
		crud("/api/v1/dashboards", &f.dashboards, func(id string, b object) object {
			if f.uuid {
				return object{"id": 7, "uuid": id, "data": b}
			}
			return object{"id": id, "data": b}
		})
		crud("/api/v1/rules", &f.rules, rule)
	} else {
		mux.HandleFunc("GET /api/v2/dashboards", func(w http.ResponseWriter, r *http.Request) {
			answer(w, 200, object{"dashboards": page(r, f.dashboards), "total": len(f.dashboards)})
		})
		mux.HandleFunc("GET /api/v3/rules", func(w http.ResponseWriter, r *http.Request) {
			answer(w, 200, object{"rules": page(r, f.rules), "total": len(f.rules)})
		})
		crud("/api/v2/dashboards", &f.dashboards, func(id string, b object) object {
			if b["generateName"] == true {
				b["name"] = "generated-" + id
			}
			b["id"], b["source"] = id, "user"
			return b
		})
		crud("/api/v2/rules", &f.rules, rule)
	}
	// SigNoz serves its web page, as a 200, for any path it does not know.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><title>SigNoz</title>"))
	})

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.fail != 0 {
			http.Error(w, "it broke; you sent "+r.Header.Get("SIGNOZ-API-KEY"), f.fail)
			return
		}
		if r.Header.Get("SIGNOZ-API-KEY") != key {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			f.writes = append(f.writes, r.Method+" "+r.URL.Path)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func idOf(o object) string {
	if u, ok := o["uuid"].(string); ok {
		return u
	}
	s, _ := o["id"].(string)
	return s
}

func client(t *testing.T, address, key string) *Client {
	t.Helper()
	c, err := New(address, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// golden compares v, as JSON, with a file in testdata.
func golden(t *testing.T, name string, v any) {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b.Bytes(), want) {
		t.Errorf("%s differs; if the change is meant, run go test ./internal/signoz -update\ngot:\n%s", path, b.String())
	}
}

var generations = map[string]fake{
	"v1":      {old: true},
	"v1 uuid": {old: true, uuid: true},
	"v2":      {},
}

func TestDashboardIsAddedThenUpdated(t *testing.T) {
	for name, f := range generations {
		t.Run(name, func(t *testing.T) {
			s := f.serve(t)
			c := client(t, s.URL+"/", key)
			ctx := context.Background()
			first, added, err := c.LoadDashboard(ctx, "Our CI", "acme-ci")
			if err != nil || !added {
				t.Fatalf("first load: added %v, error %v", added, err)
			}
			if want := s.URL + "/dashboard/new-1"; first != want {
				t.Errorf("address %s, want %s", first, want)
			}
			again, added, err := c.LoadDashboard(ctx, "Our CI", "acme-ci")
			if err != nil || added || again != first {
				t.Errorf("second load: %s, added %v, error %v", again, added, err)
			}
			if len(f.dashboards) != 1 {
				t.Errorf("%d dashboards, want 1", len(f.dashboards))
			}
			if _, added, err := c.LoadDashboard(ctx, "Other", "acme-ci"); err != nil || !added {
				t.Errorf("another title: added %v, error %v", added, err)
			}
		})
	}
}

func TestDashboardUpdateKeepsSigNozsName(t *testing.T) {
	f := fake{}
	// More than one page, and one of SigNoz's own with the same title.
	for i := range 250 {
		f.dashboards = append(f.dashboards, object{"id": fmt.Sprint("d", i), "source": "user", "spec": object{"display": object{"name": fmt.Sprint("other ", i)}}})
	}
	title := object{"display": object{"name": "Woodpecker CI"}}
	f.dashboards = append(f.dashboards,
		object{"id": "theirs", "source": "integration", "name": "x", "spec": title},
		object{"id": "ours", "source": "user", "name": "woodpecker-ci-abc", "spec": title})
	s := f.serve(t)
	if _, added, err := client(t, s.URL, key).LoadDashboard(context.Background(), "Woodpecker CI", "woodpecker"); err != nil || added {
		t.Fatalf("added %v, error %v", added, err)
	}
	if want := []string{"PUT /api/v2/dashboards/ours"}; !reflect.DeepEqual(f.writes, want) {
		t.Errorf("writes %v, want %v", f.writes, want)
	}
	if got := f.dashboards[251]["name"]; got != "woodpecker-ci-abc" {
		t.Errorf("name %v: SigNoz refuses an update that changes it", got)
	}
}

func TestDashboardTemplates(t *testing.T) {
	for name, template := range map[string][]byte{"v1": dashboardV1, "v2": dashboardV2} {
		d, err := dashboard(template, `The "CI"`, `it's\ours`)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(d)
		if strings.Contains(string(b), "${") {
			t.Errorf("%s: a setting was not filled in", name)
		}
		// Every query is limited to the service: one per panel, two for the failure rate.
		want := `it's\\ours`
		if name == "v2" {
			want = `service.name = 'it\\'s\\\\ours'`
		}
		if n := strings.Count(string(b), want); n != 5 {
			t.Errorf("%s: %d queries name the service, want 5", name, n)
		}
	}
}

func TestRules(t *testing.T) {
	slow, err := ParseSlowSteps(`{"limit_seconds": 60, "limits": {"unit": 120, "engine wait": 30, "it's": 5.5}}`)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "rules.json", Rules(slow, []string{"wait for room", "engine wait"}, "acme-ci"))
	golden(t, "rules_default.json", Rules(SlowSteps{LimitSeconds: 300}, nil, "woodpecker"))
}

func TestSQLQuote(t *testing.T) {
	// SigNoz fills in {{x}}, [[x]] and $x before ClickHouse reads the query.
	got := sqlQuote(`a'b\c {{x}} [[y]] $z`)
	if want := `'a\'b\\c \x7B\x7Bx}} \x5B\x5By]] \x24z'`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func names(rules []object) []string {
	var out []string
	for _, r := range rules {
		out = append(out, r["alert"].(string))
	}
	slices.Sort(out)
	return out
}

func TestRulesAreOneSet(t *testing.T) {
	for name, f := range generations {
		t.Run(name, func(t *testing.T) {
			// Enough of the user's own rules that ours are on a second page.
			for i := range 230 {
				f.rules = append(f.rules, object{"id": fmt.Sprint("u", i), "alert": fmt.Sprint("mine ", i), "mark": "untouched"})
			}
			f.rules = append(f.rules, object{"id": "near", "alert": "not suchaq: slow", "mark": "untouched"})
			theirs := len(f.rules)
			f.rules = append(f.rules, object{"id": "dup1", "alert": "suchaq: slow steps"}, object{"id": "dup2", "alert": "suchaq: slow steps"})
			s := f.serve(t)
			c := client(t, s.URL, key)
			load := func(s SlowSteps, want Loaded) {
				t.Helper()
				got, err := c.LoadRules(context.Background(), Rules(s, nil, "woodpecker"))
				if err != nil || got != want {
					t.Fatalf("got %+v, %v; want %+v", got, err, want)
				}
			}
			both := SlowSteps{LimitSeconds: 60, Limits: map[string]float64{"unit": 120, "lint": 30}}
			load(both, Loaded{Added: 5, Updated: 1, Deleted: 1})
			load(both, Loaded{Updated: 6})
			load(SlowSteps{LimitSeconds: 60, Limits: map[string]float64{"unit": 120}}, Loaded{Updated: 4, Deleted: 2})

			want := []string{"suchaq: slow log span unit", "suchaq: slow log spans", "suchaq: slow step unit", "suchaq: slow steps"}
			if got := names(f.rules[theirs:]); !reflect.DeepEqual(got, want) {
				t.Errorf("rules %q, want %q", got, want)
			}
			for _, r := range f.rules[:theirs] {
				if r["mark"] != "untouched" {
					t.Errorf("rule %v was changed", r["alert"])
				}
			}
			for _, w := range f.writes {
				if regexp.MustCompile(`/(u\d+|near)$`).MatchString(w) {
					t.Errorf("wrote to a rule that is not suchaq's: %s", w)
				}
			}
		})
	}
}

func TestFailuresNameTheCauseAndHideTheKey(t *testing.T) {
	ok := (&fake{}).serve(t)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed, with the key %q", r.Header.Get("SIGNOZ-API-KEY"))
	}))
	defer elsewhere.Close()
	redirect := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusMovedPermanently))
	defer redirect.Close()
	collector := httptest.NewServer(http.NotFoundHandler())
	defer collector.Close()

	for name, c := range map[string]struct{ url, key, want string }{
		"wrong key":   {ok.URL, "sz-wrong-key", "refused signoz_api_key (HTTP 401)"},
		"weak key":    {(&fake{fail: 403}).serve(t).URL, key, "refused signoz_api_key (HTTP 403)"},
		"broken":      {(&fake{fail: 500}).serve(t).URL, key, "HTTP 500: it broke; you sent ***"},
		"unreachable": {gone.URL, key, "can't be reached at signoz_url " + gone.URL},
		"redirect":    {redirect.URL, key, "redirects (HTTP 301)"},
		"not SigNoz":  {collector.URL, key, "has no SigNoz API"},
	} {
		t.Run(name, func(t *testing.T) {
			cl := client(t, c.url, c.key)
			_, _, dashErr := cl.LoadDashboard(context.Background(), "CI", "woodpecker")
			_, ruleErr := cl.LoadRules(context.Background(), Rules(SlowSteps{LimitSeconds: 1}, nil, "woodpecker"))
			for _, err := range []error{dashErr, ruleErr} {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("error %v, want it to say %q", err, c.want)
				} else if strings.Contains(err.Error(), c.key) {
					t.Errorf("the key is in the error: %v", err)
				}
			}
		})
	}
}

func TestAWriteAnsweredWithAPageFails(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == rulesV3List {
			_, _ = w.Write([]byte(`{"data": {"rules": [], "total": 0}}`))
			return
		}
		_, _ = w.Write([]byte("<!doctype html>"))
	}))
	defer s.Close()
	done, err := client(t, s.URL, key).LoadRules(context.Background(), Rules(SlowSteps{LimitSeconds: 1}, nil, "x"))
	if err == nil || done.Added != 0 {
		t.Errorf("got %+v, %v; want an error", done, err)
	}
}

func TestSettings(t *testing.T) {
	for _, c := range []struct{ url, key, want string }{
		{"", key, "signoz_url is not set"},
		{"signoz.example", key, "signoz_url is not an http(s) address"},
		{"https://me:pw@signoz.example", key, "plain address"},
		{"https://signoz.example", " \n", "signoz_api_key is not set"},
		{"https://signoz.example", "a\nb", "a character that can't be in a key"},
	} {
		if _, err := New(c.url, c.key, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("New(%q): %v, want %q", c.url, err, c.want)
		}
	}
	for text, want := range map[string]string{
		"":                       "slow_steps is not set",
		"60":                     "slow_steps: not {limit_seconds",
		`{"limits": {"a": 1}}`:   "limit_seconds must be above 0",
		`{"limit_secs": 1}`:      "unknown field",
		`{"limit_seconds": 1} x`: "there is more after it",
		`{"limit_seconds": 1, "limits": {"a": 0}}`: `the limit of "a" must be above 0`,
		`{"limit_seconds": 1, "limits": {"": 1}}`:  "a name in limits is empty",
	} {
		if _, err := ParseSlowSteps(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseSlowSteps(%q): %v, want %q", text, err, want)
		}
	}
	for text, want := range map[string][]string{
		"":                               {},
		"wait for room, engine wait":     {"wait for room", "engine wait"},
		`["wait for room", "a, b", " "]`: {"wait for room", "a, b"},
	} {
		if got, err := ParseNames("log_span_waits", text); err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseNames(%q): %q, %v; want %q", text, got, err, want)
		}
	}
	if _, err := ParseNames("log_span_waits", "[1]"); err == nil || !strings.Contains(err.Error(), "log_span_waits") {
		t.Errorf("a list of numbers: %v", err)
	}
}
