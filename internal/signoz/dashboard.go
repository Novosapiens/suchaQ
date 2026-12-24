package signoz

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// The same four panels, in the format each generation of SigNoz's API takes.
// ${title} and ${service_name} are filled in from the settings.
var (
	//go:embed dashboard_v1.json
	dashboardV1 []byte
	//go:embed dashboard_v2.json
	dashboardV2 []byte
)

const (
	dashboardsV1 = "/api/v1/dashboards"
	dashboardsV2 = "/api/v2/dashboards"
)

// quote writes a value as a string in SigNoz's filter language.
func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// fill puts the settings into every string of a dashboard.
func fill(v any, r *strings.Replacer) any {
	switch x := v.(type) {
	case string:
		return r.Replace(x)
	case []any:
		for i := range x {
			x[i] = fill(x[i], r)
		}
	case map[string]any:
		for k := range x {
			x[k] = fill(x[k], r)
		}
	}
	return v
}

func dashboard(template []byte, title, service string) (map[string]any, error) {
	var d map[string]any
	if err := json.Unmarshal(template, &d); err != nil {
		return nil, err
	}
	fill(d, strings.NewReplacer("'${service_name}'", quote(service), "${service_name}", service, "${title}", title))
	return d, nil
}

// identity is how SigNoz names a dashboard: id, or uuid in older versions.
type identity struct {
	ID   string `json:"id"`
	UUID string `json:"uuid"`
}

// UnmarshalJSON takes a numeric id too: versions with uuid had one, and it is
// not the id their API wants.
func (i *identity) UnmarshalJSON(b []byte) error {
	var raw struct {
		ID   any    `json:"id"`
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	i.ID, _ = raw.ID.(string)
	i.UUID = raw.UUID
	return nil
}

func (i identity) value() string {
	if i.ID != "" {
		return i.ID
	}
	return i.UUID
}

// LoadDashboard adds the CI dashboard, or replaces the one with its title. It
// returns the dashboard's address and whether it was added.
func (c *Client) LoadDashboard(ctx context.Context, title, service string) (address string, added bool, err error) {
	if title == "" {
		return "", false, errors.New("signoz_dashboard_title is empty")
	}
	if service == "" {
		return "", false, errors.New("service_name is empty")
	}
	id, added, err := c.loadDashboardV1(ctx, title, service)
	if errors.Is(err, errMissing) {
		id, added, err = c.loadDashboardV2(ctx, title, service)
	}
	if errors.Is(err, errMissing) {
		err = c.noAPI("listing dashboards")
	}
	if err != nil {
		return "", false, err
	}
	return c.base + "/dashboard/" + url.PathEscape(id), added, nil
}

// put replaces the dashboard with this id, or adds one when id is empty.
func (c *Client) put(ctx context.Context, path, id string, body any) (string, bool, error) {
	if id != "" {
		return id, false, c.call(ctx, http.MethodPut, path+"/"+url.PathEscape(id), body, nil, "updating the dashboard")
	}
	var made identity
	if err := c.call(ctx, http.MethodPost, path, body, &made, "adding the dashboard"); err != nil {
		return "", false, err
	}
	return made.value(), true, nil
}

func (c *Client) loadDashboardV1(ctx context.Context, title, service string) (string, bool, error) {
	var raw []json.RawMessage
	if err := c.call(ctx, http.MethodGet, dashboardsV1, nil, &raw, "listing dashboards"); err != nil {
		return "", false, err
	}
	var id string
	for _, r := range raw {
		var have struct {
			Data struct {
				Title string `json:"title"`
			} `json:"data"`
		}
		var ident identity
		if json.Unmarshal(r, &have) != nil || json.Unmarshal(r, &ident) != nil {
			continue // not one suchaq made
		}
		if have.Data.Title == title {
			id = ident.value()
			break
		}
	}
	body, err := dashboard(dashboardV1, title, service)
	if err != nil {
		return "", false, err
	}
	return c.put(ctx, dashboardsV1, id, body)
}

func (c *Client) loadDashboardV2(ctx context.Context, title, service string) (string, bool, error) {
	var id, name string
	err := pages(func(query string) (int, int, error) {
		var page struct {
			Total      int `json:"total"`
			Dashboards []struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				Source string `json:"source"`
				Spec   struct {
					Display struct {
						Name string `json:"name"`
					} `json:"display"`
				} `json:"spec"`
			} `json:"dashboards"`
		}
		if err := c.call(ctx, http.MethodGet, dashboardsV2+query, nil, &page, "listing dashboards"); err != nil {
			return 0, 0, err
		}
		for _, d := range page.Dashboards {
			// SigNoz's own dashboards can't be changed, whatever their title.
			if id == "" && d.Spec.Display.Name == title && (d.Source == "" || d.Source == "user") {
				id, name = d.ID, d.Name
			}
		}
		return len(page.Dashboards), page.Total, nil
	})
	if err != nil {
		return "", false, err
	}
	body, err := dashboard(dashboardV2, title, service)
	if err != nil {
		return "", false, err
	}
	if id != "" {
		body["name"] = name // SigNoz's own name for it, which can't change
	} else {
		body["generateName"] = true
	}
	return c.put(ctx, dashboardsV2, id, body)
}
