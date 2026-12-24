package signoz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// RulePrefix starts the name of every rule suchaq loads. A rule without it is
// never changed.
const RulePrefix = "suchaq: slow"

const (
	rulesV1     = "/api/v1/rules"
	rulesV2     = "/api/v2/rules"
	rulesV3List = "/api/v3/rules"
)

// SlowSteps is the slow_steps setting.
type SlowSteps struct {
	// LimitSeconds is the limit of every step and log span without its own.
	LimitSeconds float64 `json:"limit_seconds"`
	// Limits holds the names with a limit of their own, in seconds.
	Limits map[string]float64 `json:"limits"`
}

// ParseSlowSteps reads the slow_steps setting, a JSON object.
func ParseSlowSteps(text string) (SlowSteps, error) {
	var s SlowSteps
	if strings.TrimSpace(text) == "" {
		return s, errors.New("slow_steps is not set: give at least a limit, such as {limit_seconds: 300}")
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("slow_steps: not {limit_seconds, limits: {name: seconds}}: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return s, errors.New("slow_steps: not {limit_seconds, limits: {name: seconds}}: there is more after it")
	}
	if s.LimitSeconds <= 0 {
		return s, errors.New("slow_steps: limit_seconds must be above 0")
	}
	for name, limit := range s.Limits {
		if strings.TrimSpace(name) == "" {
			return s, errors.New("slow_steps: a name in limits is empty")
		}
		if limit <= 0 {
			return s, fmt.Errorf("slow_steps: the limit of %q must be above 0", name)
		}
	}
	return s, nil
}

// ParseNames reads a list of names: a JSON list, or names split by commas,
// which is how Woodpecker passes a plain list.
func ParseNames(setting, text string) ([]string, error) {
	text = strings.TrimSpace(text)
	var names []string
	if strings.HasPrefix(text, "[") {
		if err := json.Unmarshal([]byte(text), &names); err != nil {
			return nil, fmt.Errorf("%s: not a list of names: %w", setting, err)
		}
	} else {
		names = strings.Split(text, ",")
	}
	out := names[:0]
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out, nil
}

// kind is one of the two sorts of span that get rules.
type kind struct {
	label  string // the rule's kind label
	one    string // in the name of a rule for one name
	many   string // in the name of the rule for all others
	key    string // the alert label that holds the span's name
	column string // where SigNoz's table of spans has that name
	filter string // picks this kind's spans
}

var kinds = []kind{
	{
		label: "step", one: "step", many: "steps",
		key:    "cicd.pipeline.task.name",
		column: "attributes_string['cicd.pipeline.task.name']",
		filter: "mapContains(attributes_string, 'woodpecker.step.type')",
	},
	{
		// Only steps and log spans carry their workflow's name, and only steps a type.
		label: "log_span", one: "log span", many: "log spans",
		key:    "name",
		column: "name",
		filter: "mapContains(attributes_string, 'woodpecker.workflow.name') AND NOT mapContains(attributes_string, 'woodpecker.step.type')",
	},
}

// sqlQuote writes a value as a string in ClickHouse's SQL. SigNoz fills in
// {{name}}, [[name]] and $name before it runs a query, so those characters are
// written as escapes.
func sqlQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, `{`, `\x7B`, `[`, `\x5B`, `$`, `\x24`).Replace(s) + "'"
}

// query is the p75 of each name's spans over the rule's whole window, as one
// point at the window's end.
//
// It is SQL because SigNoz's query builder can't say this. The builder cuts
// the window into buckets, and a rule skips every bucket that is not wholly
// inside its window. A bucket as long as the window almost never is, so such a
// rule would never fire, and shorter buckets would each get a p75 of their own.
func (k kind) query(service, names string) string {
	where := []string{
		"timestamp >= fromUnixTimestamp64Milli(toInt64({{.start_timestamp_ms}}))",
		"timestamp < fromUnixTimestamp64Milli(toInt64({{.end_timestamp_ms}}))",
		// The table is sorted by this: the start of a span's half hour.
		"ts_bucket_start >= intDiv({{.start_timestamp_ms}}, 1000) - 1800",
		"ts_bucket_start <= intDiv({{.end_timestamp_ms}}, 1000)",
		"resources_string['service.name'] = " + sqlQuote(service),
		k.filter,
	}
	if names != "" {
		where = append(where, k.column+" "+names)
	}
	return "SELECT toDateTime(intDiv({{.end_timestamp_ms}}, 1000)) AS ts, " +
		"toString(" + k.column + ") AS `" + k.key + "`, " +
		"quantile(0.75)(duration_nano) AS value " +
		"FROM signoz_traces.distributed_signoz_index_v3 " +
		"WHERE " + strings.Join(where, " AND ") + " " +
		"GROUP BY `" + k.key + "`"
}

func (k kind) rule(name string, limit float64, service, names string) map[string]any {
	return map[string]any{
		"alert":         name,
		"alertType":     "TRACES_BASED_ALERT",
		"ruleType":      "threshold_rule",
		"schemaVersion": "v2alpha1",
		"version":       "v5",
		"disabled":      false,
		"labels":        map[string]any{"source": "suchaq", "kind": k.label},
		"annotations": map[string]any{
			"summary":     "CI " + k.one + " {{$" + k.key + "}} is slow",
			"description": "Its p75 over the last 7 days is {{$value}}, above its limit of {{$threshold}}.",
		},
		"evaluation": map[string]any{
			"kind": "rolling",
			"spec": map[string]any{"evalWindow": "168h0m0s", "frequency": "1h0m0s"},
		},
		// SigNoz refuses a rule that names no notification channel, unless the
		// user's own routing policies decide where its alerts go.
		"notificationSettings": map[string]any{
			"groupBy":   []any{},
			"usePolicy": true,
			"renotify":  map[string]any{"enabled": false, "interval": "24h0m0s", "alertStates": []any{}},
		},
		"condition": map[string]any{
			"selectedQueryName": "A",
			"thresholds": map[string]any{
				"kind": "basic",
				"spec": []any{map[string]any{
					"name": "warning", "op": "1", "matchType": "1", // above, at least once
					"target": limit, "targetUnit": "s", "channels": []any{},
				}},
			},
			"compositeQuery": map[string]any{
				"queryType": "clickhouse_sql", "panelType": "graph", "unit": "ns",
				"queries": []any{map[string]any{
					"type": "clickhouse_sql",
					"spec": map[string]any{
						"name": "A", "disabled": false, "legend": "{{" + k.key + "}}",
						"query": k.query(service, names),
					},
				}},
			},
		},
	}
}

// Rules builds the rules for the settings: for steps and for log spans, one
// rule at the default limit and one for each name with its own limit. waits
// are log spans that no rule counts.
func Rules(s SlowSteps, waits []string, service string) []map[string]any {
	var rules []map[string]any
	own := slices.Sorted(maps.Keys(s.Limits))
	for _, k := range kinds {
		left := slices.Clone(own)
		if k.label == "log_span" {
			left = append(left, waits...)
			slices.Sort(left)
			left = slices.Compact(left)
		}
		except := ""
		if len(left) > 0 {
			quoted := make([]string, len(left))
			for i, n := range left {
				quoted[i] = sqlQuote(n)
			}
			except = "NOT IN (" + strings.Join(quoted, ", ") + ")"
		}
		rules = append(rules, k.rule(RulePrefix+" "+k.many, s.LimitSeconds, service, except))
		for _, n := range own {
			if k.label == "log_span" && slices.Contains(waits, n) {
				continue
			}
			rules = append(rules, k.rule(RulePrefix+" "+k.one+" "+n, s.Limits[n], service, "= "+sqlQuote(n)))
		}
	}
	return rules
}

type listedRule struct {
	ID    string `json:"id"`
	Alert string `json:"alert"`
}

// listRules returns every rule, and the path rules are written at.
func (c *Client) listRules(ctx context.Context) ([]listedRule, string, error) {
	const what = "listing alert rules"
	var page struct {
		Total int          `json:"total"`
		Rules []listedRule `json:"rules"`
	}
	err := c.call(ctx, http.MethodGet, rulesV1, nil, &page, what)
	if err == nil {
		return page.Rules, rulesV1, nil
	}
	if !errors.Is(err, errMissing) {
		return nil, "", err
	}
	var all []listedRule
	err = pages(func(query string) (int, int, error) {
		page.Rules, page.Total = nil, 0
		if err := c.call(ctx, http.MethodGet, rulesV3List+query, nil, &page, what); err != nil {
			return 0, 0, err
		}
		all = append(all, page.Rules...)
		return len(page.Rules), page.Total, nil
	})
	if errors.Is(err, errMissing) {
		err = c.noAPI(what)
	}
	return all, rulesV2, err
}

// Loaded is what LoadRules did.
type Loaded struct{ Added, Updated, Deleted int }

// LoadRules makes SigNoz's rules named with RulePrefix exactly these: each
// replaces the rule with its name or is added, and the others are deleted.
func (c *Client) LoadRules(ctx context.Context, rules []map[string]any) (Loaded, error) {
	var done Loaded
	have, path, err := c.listRules(ctx)
	if err != nil {
		return done, err
	}
	ours := map[string][]string{} // ids by name
	for _, r := range have {
		if strings.HasPrefix(r.Alert, RulePrefix) {
			ours[r.Alert] = append(ours[r.Alert], r.ID)
		}
	}
	for _, r := range rules {
		name := r["alert"].(string)
		if ids := ours[name]; len(ids) > 0 {
			if err := c.call(ctx, http.MethodPut, path+"/"+url.PathEscape(ids[0]), r, nil, fmt.Sprintf("updating the alert rule %q", name)); err != nil {
				return done, err
			}
			ours[name] = ids[1:] // a second rule with the name is stale
			done.Updated++
			continue
		}
		if err := c.call(ctx, http.MethodPost, path, r, nil, fmt.Sprintf("adding the alert rule %q", name)); err != nil {
			return done, err
		}
		done.Added++
	}
	for _, name := range slices.Sorted(maps.Keys(ours)) {
		for _, id := range ours[name] {
			if err := c.call(ctx, http.MethodDelete, path+"/"+url.PathEscape(id), nil, nil, fmt.Sprintf("deleting the alert rule %q", name)); err != nil {
				return done, err
			}
			done.Deleted++
		}
	}
	return done, nil
}
