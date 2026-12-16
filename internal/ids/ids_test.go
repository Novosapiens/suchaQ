package ids

import "testing"

// The expected values were computed outside Go, with
//
//	printf '%s' "woodpecker acme/app 42 1765000000 trace" | shasum -a 256 | cut -c1-32
//
// so they pin the scheme as a shell script would compute it.
func TestScheme(t *testing.T) {
	k := Key{Repo: "acme/app", Number: 42, Created: 1765000000}
	cases := []struct{ name, got, want string }{
		{"trace", k.Trace().String(), "dab3bcfa5ef8c069b8e1f0f06ea1af7a"},
		{"root", k.Root().String(), "f7290e38937413db"},
		{"workflow", k.Workflow("test").String(), "936e59abfcb24d17"},
		{"queued", k.Queued("test").String(), "30f346406116f2da"},
		{"step", k.Step("test", "unit").String(), "f4538859eebeccde"},
		{"service", k.Service("test", "postgres").String(), "7f517dad0c7d6c5d"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, c.got, c.want)
		}
	}
	if got, want := Traceparent(k.Trace(), k.Workflow("test")), "00-dab3bcfa5ef8c069b8e1f0f06ea1af7a-936e59abfcb24d17-01"; got != want {
		t.Errorf("traceparent: got %s, want %s", got, want)
	}
}

func TestCreatedSeparatesRenumberedPipelines(t *testing.T) {
	a := Key{Repo: "acme/app", Number: 1, Created: 100}
	b := Key{Repo: "acme/app", Number: 1, Created: 200}
	if a.Trace() == b.Trace() {
		t.Fatal("pipelines with the same number but different creation times share a trace id")
	}
}
