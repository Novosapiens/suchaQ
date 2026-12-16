// Command record saves real pipelines from public Woodpecker servers as test
// data for replay_test.go. It keeps only the fields suchak reads, so author
// names, emails and commit messages are left out.
//
//	go run ./testdata/real/record
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Novosapiens/suchak/internal/woodpecker"
)

type source struct {
	Server string
	Repo   string
	Count  int
}

// Public repos with varied pipelines: services, plugins, matrix-like
// workflows, failures, kills and blocked runs.
var sources = []source{
	{"https://ci.woodpecker-ci.org", "woodpecker-ci/woodpecker", 50},
	{"https://ci.woodpecker-ci.org", "woodpecker-ci/plugin-git", 25},
	{"https://ci.codeberg.org", "dnkl/foot", 40},
	{"https://ci.codeberg.org", "Codeberg/pages-server", 40},
	{"https://ci.codeberg.org", "Codeberg-CI/examples", 25},
	{"https://ci.codeberg.org", "Codeberg/Documentation", 25},
}

// File is one repo's recorded pipelines.
type File struct {
	Server    string                 `json:"server"`
	Recorded  string                 `json:"recorded"`
	Repo      *woodpecker.Repo       `json:"repo"`
	Pipelines []*woodpecker.Pipeline `json:"pipelines"`
}

var client = &http.Client{Timeout: 30 * time.Second}

func get(url string, out any) error {
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "suchak-testdata-recorder")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func main() {
	dir := filepath.Join("testdata", "real")
	for _, s := range sources {
		var repo woodpecker.Repo
		if err := get(s.Server+"/api/repos/lookup/"+s.Repo, &repo); err != nil {
			fail(err)
		}
		var list []woodpecker.Pipeline
		if err := get(fmt.Sprintf("%s/api/repos/%d/pipelines?per_page=%d", s.Server, repo.ID, s.Count), &list); err != nil {
			fail(err)
		}
		f := File{Server: s.Server, Recorded: time.Now().UTC().Format("2006-01-02"), Repo: &repo}
		for _, p := range list {
			var full woodpecker.Pipeline
			if err := get(fmt.Sprintf("%s/api/repos/%d/pipelines/%d", s.Server, repo.ID, p.Number), &full); err != nil {
				fmt.Fprintln(os.Stderr, "skipping:", err)
				continue
			}
			f.Pipelines = append(f.Pipelines, &full)
			time.Sleep(300 * time.Millisecond) // go easy on public servers
		}
		host := strings.TrimPrefix(strings.TrimPrefix(s.Server, "https://"), "http://")
		name := filepath.Join(dir, host+"__"+strings.ReplaceAll(s.Repo, "/", "__")+".json")
		b, _ := json.MarshalIndent(f, "", " ")
		if err := os.WriteFile(name, append(b, '\n'), 0o644); err != nil {
			fail(err)
		}
		fmt.Printf("%s: %d pipelines\n", name, len(f.Pipelines))
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
