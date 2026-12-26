package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The OUTCOME line is the whole contract with score.py: the last one wins, split writes reassemble,
// and output without one is an error of the scorer.
func TestOutcome(t *testing.T) {
	w := &tailWriter{max: 3}
	w.Write([]byte("runner noise\nOUTCOME {\"outcome\": \"rejected\", \"reason\": \"old\"}\nmore\n"))
	w.Write([]byte("OUTCOME {\"outcome\": \"jobs_failed\", \"reason\": \"x\", \"res"))
	w.Write([]byte("ult\": \"a/b/0.1.0/p/h/10k\"}\n"))
	o, ok := w.outcome()
	if !ok || o.Outcome != "jobs_failed" || o.Result != "a/b/0.1.0/p/h/10k" || !o.scored() {
		t.Fatalf("got %+v, %v", o, ok)
	}
	if len(w.lines) != 3 {
		t.Fatalf("tail kept %d lines, want 3", len(w.lines))
	}
	if _, ok := (&tailWriter{max: 5}).outcome(); ok {
		t.Fatal("no OUTCOME line must not parse")
	}
	w = &tailWriter{max: 5}
	w.Write([]byte("OUTCOME not json\n"))
	if _, ok := w.outcome(); ok {
		t.Fatal("a malformed OUTCOME line must not parse")
	}
}

// The config file is flat YAML: comments, quoted values, and values that contain colons (URLs).
func TestReadConfig(t *testing.T) {
	f := t.TempDir() + "/c.yaml"
	os.WriteFile(f, []byte(`# runner config
github-token: "ghp_abc#def"   
public-url: https://runner.example.org:8443  # trailing comment
size: '50k'
push: true
`), 0o600)
	cfg, err := readConfig(f)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"github-token": "ghp_abc#def", "public-url": "https://runner.example.org:8443", "size": "50k", "push": "true"}
	for k, v := range want {
		if cfg[k] != v {
			t.Errorf("%s = %q, want %q", k, cfg[k], v)
		}
	}
	if cfg, err := readConfig(t.TempDir() + "/missing.yaml"); cfg != nil || err != nil {
		t.Errorf("a missing config is no config: %v %v", cfg, err)
	}
}

// Published logs name no host paths, even when a path arrives split across two writes.
func TestRedact(t *testing.T) {
	var out strings.Builder
	d := &redactWriter{w: &out, r: strings.NewReplacer("/srv/sc-brrr", "<repo>", "/home/u", "~")}
	d.Write([]byte("-> /srv/sc-b"))
	d.Write([]byte("rrr/runs/x/results\nlog: /home/u/.local/state/l"))
	d.Flush()
	if got, want := out.String(), "-> <repo>/runs/x/results\nlog: ~/.local/state/l"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// An entry pushed to incoming/ while another is being scored: the runner's push still goes through, and the new entry stays queued.
func TestPushRepoDiverged(t *testing.T) {
	d := t.TempDir()
	gitName, gitEmail = "t", "t@example.org"
	defer func() { gitName, gitEmail = "", "" }()
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := git(dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(dir, name string) {
		t.Helper()
		p := filepath.Join(d, dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a, b := filepath.Join(d, "a"), filepath.Join(d, "b")
	run(d, "init", "-q", "--bare", "-b", "main", "o")
	run(d, "clone", "-q", "o", "a")
	write("a", "incoming/x/one.yaml")
	run(a, "add", ".")
	run(a, "commit", "-qm", "one")
	run(a, "push", "-q", "-u", "origin", "HEAD:main")
	run(d, "clone", "-q", "o", "b")

	write("b", "incoming/x/two.yaml")
	run(b, "add", ".")
	run(b, "commit", "-qm", "two")
	run(b, "push", "-q")
	if err := os.MkdirAll(filepath.Join(a, "submissions/x"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(a, "mv", "incoming/x/one.yaml", "submissions/x/one.yaml")
	run(a, "commit", "-qm", "scored: one")

	if err := pushRepo(a); err != nil {
		t.Fatal(err)
	}
	if got, want := run(b, "ls-remote", "origin", "main")[:40], run(a, "rev-parse", "HEAD"); got != want {
		t.Errorf("not pushed: origin %s, local %s", got, want)
	}
	if got, want := run(a, "ls-files"), "incoming/x/two.yaml\nsubmissions/x/one.yaml"; got != want {
		t.Errorf("files %q, want %q", got, want)
	}
}
