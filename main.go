// sc-brrr-runner: the scoring service for the sc-brrr challenge.
//
// It drains the queue in a checkout of sc-brrr: every entry in incoming/<account>/ (a merged,
// reviewed submission) is scored by the challenge repo's own score.py (podman runner, main's
// code), oldest first. Then:
//
//   - scored (jobs ok or failed): the result and its log (score.log) are committed to the results
//     checkout, the scoreboard rebuilt and committed, and the entry moved to submissions/;
//   - not scored (rejected, or setup failed before any job ran): the entry is moved to failed/ with
//     <name>-<ver>.outcome.json (the reason and the end of the log). To retry, git mv it back.
//
// score.py's contract: the last "OUTCOME {json}" line of its output and its exit code. No OUTCOME
// line means the scorer itself broke: the entry stays in incoming/ and the runner stops.
//
// Configuration: flags, or the same keys in sc-brrr-runner.yaml (git-ignored; flags win), plus
// github-token, which is never a flag. With a token, git pushes with it and the runner comments on
// the entry's PR with a link to the live log, then edits the comment with the outcome. Missing
// checkouts are cloned. -listen serves the live page and every kept log.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Outcome is score.py's OUTCOME line.
type Outcome struct {
	Outcome string `json:"outcome"` // ok | jobs_failed | rejected | setup_failed
	Reason  string `json:"reason"`
	Result  string `json:"result,omitempty"` // result dir, relative to the results checkout
	Plan    string `json:"plan,omitempty"`
	Host    string `json:"host,omitempty"`
	Run     string `json:"run,omitempty"`
	Log     string `json:"log,omitempty"` // the runner's log, when a run started
}

func (o Outcome) scored() bool { return o.Outcome == "ok" || o.Outcome == "jobs_failed" }

type config struct {
	repo, results, size, state string
	sizes                      string // the ladder, e.g. "10k,50k,100k": climbed in order, stopped at the first size that doesn't score ok
	dataCache                  string // the host's input cache (HF cache layout), filled and mounted by runner.py
	repoURL, resultsURL        string
	publicURL                  string        // where -listen is reachable from outside, for the PR comment
	baselines                  string        // the plan's baselines to score on a schedule, e.g. "rsc,scanpy"
	baselineEvery              time.Duration // how often; 0: never
	push, comment              bool
	gh                         *github // nil without a token, or with comments off
	redact                     *strings.Replacer
}

// token is the GitHub token: git pushes with it; it never reaches score.py or the submissions.
var token string

// gitName, gitEmail: who the runner's commits are by (e.g. the bot account); empty: git's own config.
var gitName, gitEmail string

func main() {
	home, _ := os.UserHomeDir()
	var c config
	var watch time.Duration
	cfgPath := flag.String("config", "sc-brrr-runner.yaml", "config file: flag names as keys, plus github-token (missing: flags only)")
	flag.StringVar(&c.repo, "repo", "../sc-brrr", "checkout of the challenge repo (score.py, incoming/)")
	flag.StringVar(&c.results, "results", "../sc-brrr-results", "checkout of the results repo")
	flag.StringVar(&c.repoURL, "repo-url", "https://github.com/btraven00/sc-brrr", "cloned into -repo if missing; its PRs get the comments")
	flag.StringVar(&c.resultsURL, "results-url", "https://github.com/btraven00/sc-brrr-results", "cloned into -results if missing")
	listen := flag.String("listen", "", "serve the live page and the kept logs here (e.g. 127.0.0.1:8080)")
	flag.StringVar(&c.publicURL, "public-url", "", "the live page's public address, linked from PR comments (e.g. https://runner.example.org)")
	flag.StringVar(&c.size, "size", "10k", "input size to score on (without sizes)")
	flag.StringVar(&c.sizes, "sizes", "", "the size ladder, e.g. 10k,50k,100k: each in order, stopping at the first that doesn't score ok")
	flag.StringVar(&c.dataCache, "data-cache", "cache", "input cache: runner.py downloads each input once, checks its sha256, mounts it read-only")
	flag.StringVar(&c.state, "state", filepath.Join(home, ".local/state/sc-brrr-runner"), "kept logs and the lock")
	flag.BoolVar(&c.push, "push", false, "push both repos after each entry (without it, everything stays local)")
	flag.BoolVar(&c.comment, "comment", false, "comment on the entry's PR (live-log link, then the outcome), as the token's owner")
	flag.StringVar(&gitName, "git-name", "", "author and committer of the runner's commits (empty: git's config)")
	flag.StringVar(&gitEmail, "git-email", "", "their email, e.g. <id>+<bot>@users.noreply.github.com")
	flag.StringVar(&c.baselines, "baselines", "", "the plan's baselines to score on a schedule, comma-separated (rsc, scanpy)")
	flag.DurationVar(&c.baselineEvery, "baseline-every", 0, "score the baselines this often, between queue entries (0: never)")
	flag.DurationVar(&watch, "watch", 0, "keep polling at this interval (0: drain the queue once and exit)")
	flag.Parse()
	if err := applyConfig(*cfgPath); err != nil {
		log.Fatal(err)
	}
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	if c.comment {
		if c.gh = newGitHub(token, c.repoURL); c.gh == nil {
			log.Fatal("-comment needs github-token (config) or $GH_TOKEN, and a github.com -repo-url")
		}
	}
	for _, p := range []*string{&c.repo, &c.results, &c.state, &c.dataCache} {
		*p, _ = filepath.Abs(*p)
	}
	// the host itself (limits.yaml in the challenge repo, e.g. hardware counters for every job):
	// refuse to start rather than score runs whose timings can't be checked
	check := exec.Command("pixi", "run", "-e", "ob", "python", "runner.py", "--check-host")
	check.Dir, check.Env = c.repo, scrubbedEnv()
	if out, err := check.CombinedOutput(); err != nil {
		log.Fatalf("host check failed (runner.py --check-host in %s):\n%s", c.repo, strings.TrimSpace(string(out)))
	}
	// what gets published (served and committed logs, failure records, PR comments) names no host
	// paths; most specific first, as the replacer tries its pairs in order
	c.redact = strings.NewReplacer(c.repo, "<repo>", c.results, "<results>", c.state, "<state>", c.dataCache, "<data-cache>", home, "~")
	if err := os.MkdirAll(filepath.Join(c.state, "logs"), 0o755); err != nil {
		log.Fatal(err)
	}
	unlock, err := lock(filepath.Join(c.state, "lock"))
	if err != nil {
		log.Fatal(err)
	}
	defer unlock()
	for dir, url := range map[string]string{c.repo: c.repoURL, c.results: c.resultsURL} {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			log.Printf("cloning %s into %s", url, dir)
			if _, err := git(filepath.Dir(dir), "clone", "-q", url, dir); err != nil {
				log.Fatal(err)
			}
		}
	}
	if *listen != "" {
		go serve(*listen, filepath.Join(c.state, "logs"))
	}

	for {
		if err := drain(c); err != nil {
			log.Fatal(err) // ponytail: stop on any scorer/infra error; a supervisor (systemd) restarts
		}
		if err := baselinesIfDue(c); err != nil {
			log.Fatal(err)
		}
		if watch == 0 {
			return
		}
		time.Sleep(watch)
	}
}

// applyConfig sets every flag the command line left alone from the config file, and the token.
func applyConfig(path string) error {
	cfg, err := readConfig(path)
	if err != nil || cfg == nil {
		return err
	}
	onCLI := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { onCLI[f.Name] = true })
	for k, v := range cfg {
		switch {
		case k == "github-token":
			token = v
		case k == "config" || flag.Lookup(k) == nil:
			return fmt.Errorf("%s: unknown key %q (keys are the flag names, plus github-token)", path, k)
		case !onCLI[k]:
			if err := flag.Set(k, v); err != nil {
				return fmt.Errorf("%s: %s: %w", path, k, err)
			}
		}
	}
	return nil
}

// readConfig reads a flat YAML file of "key: value" lines (comments, quoted values). Missing: nil.
// ponytail: flat keys only; a YAML library once the config needs nesting
func readConfig(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o077 != 0 {
		log.Printf("warning: %s is readable by other users and may hold a token: chmod 600 %s", path, path)
	}
	cfg := map[string]string{}
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("%s:%d: want key: value", path, i+1)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(v, `"`):
			if v, err = strconv.Unquote(v); err != nil {
				return nil, fmt.Errorf("%s:%d: bad double-quoted value", path, i+1)
			}
		case strings.HasPrefix(v, "'"):
			if len(v) < 2 || !strings.HasSuffix(v, "'") {
				return nil, fmt.Errorf("%s:%d: bad single-quoted value", path, i+1)
			}
			v = v[1 : len(v)-1]
		default:
			if j := strings.Index(v, " #"); j >= 0 {
				v = strings.TrimSpace(v[:j])
			}
		}
		cfg[k] = v
	}
	return cfg, nil
}

// lock takes an exclusive, non-blocking flock: one runner per host.
func lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another sc-brrr-runner holds %s", path)
	}
	return func() { f.Close() }, nil
}

func drain(c config) error {
	for _, dir := range []string{c.repo, c.results} {
		if err := syncRepo(dir); err != nil {
			return err
		}
	}
	queue, err := pending(c.repo)
	if err != nil {
		return err
	}
	log.Printf("%d entr(ies) in incoming/", len(queue))
	for _, e := range queue {
		if err := score(c, e); err != nil {
			return fmt.Errorf("%s: %w", e.rel, err)
		}
	}
	return nil
}

// baselinesIfDue scores the configured baselines when the last pass is older than baseline-every.
// The time of the last pass is kept in the state dir, so a restart doesn't repeat it. A baseline that
// isn't scored (setup failed) is logged and retried at the next pass; it never moves anything.
func baselinesIfDue(c config) error {
	if c.baselines == "" || c.baselineEvery == 0 {
		return nil
	}
	stamp := filepath.Join(c.state, "baselines-last")
	if b, err := os.ReadFile(stamp); err == nil {
		if last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err == nil && time.Since(last) < c.baselineEvery {
			return nil
		}
	}
	for _, dir := range []string{c.repo, c.results} {
		if err := syncRepo(dir); err != nil {
			return err
		}
	}
	for _, id := range strings.Split(c.baselines, ",") {
		id = strings.TrimSpace(id)
		stem := "baselines/" + id
		for _, size := range c.ladder() {
			logName := time.Now().Format("20060102T150405") + "-baselines_" + id + "-" + size + ".log"
			log.Printf("baseline %s %s (log %s)", id, size, filepath.Join(c.state, "logs", logName))
			o, ok, logPath, err := c.runScore(stem+" "+size, logName, size, "--baseline", id)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("baseline %s %s: score.py gave no OUTCOME line; see %s", id, size, logPath)
			}
			log.Printf("baseline %s %s: %s: %s", id, size, o.Outcome, o.Reason)
			if o.scored() {
				if err := copyFile(logPath, filepath.Join(c.results, o.Result, "score.log")); err != nil {
					return err
				}
				if err := commitResults(c, o); err != nil {
					return err
				}
				if c.push {
					if err := pushRepo(c.results); err != nil {
						return err
					}
				}
			}
			c.cleanRun(o)
			if o.Outcome != "ok" {
				break // the ladder stops at the first size that doesn't score ok
			}
		}
	}
	return os.WriteFile(stamp, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
}

// runScore runs score.py with args, its output to the kept log (redacted) and the live page, and
// returns its OUTCOME.
// ladder is the sizes to climb: sizes if set, else size alone.
func (c config) ladder() []string {
	if c.sizes == "" {
		return []string{c.size}
	}
	var l []string
	for _, x := range strings.Split(c.sizes, ",") {
		if x = strings.TrimSpace(x); x != "" {
			l = append(l, x)
		}
	}
	return l
}

// cleanRun drops a run's out/ (inputs, outputs, envs' scratch) once its outcome is recorded: the result
// (results checkout) or the failure record holds what's kept; runs/<id>/runner.log and results/ stay.
func (c config) cleanRun(o Outcome) {
	if o.Run == "" || strings.ContainsAny(o.Run, "/\\") {
		return
	}
	if err := os.RemoveAll(filepath.Join(c.repo, "runs", o.Run, "out")); err != nil {
		log.Printf("warning: cleaning runs/%s/out: %v", o.Run, err)
	}
}

func (c config) runScore(stem, logName, size string, args ...string) (o Outcome, ok bool, logPath string, err error) {
	logPath = filepath.Join(c.state, "logs", logName)
	lf, err := os.Create(logPath)
	if err != nil {
		return o, false, logPath, err
	}
	defer lf.Close()
	live.start(stem, logName)
	tail := &tailWriter{max: 80}
	published := &redactWriter{w: lf, r: c.redact}
	cmd := exec.Command("./score.py", append([]string{"--no-commit", "--size", size, "--results", c.results}, args...)...)
	cmd.Dir, cmd.Env = c.repo, append(scrubbedEnv(), "SC_BRRR_DATA_CACHE="+c.dataCache)
	cmd.Stdout = io.MultiWriter(published, os.Stdout, tail)
	cmd.Stderr = io.MultiWriter(published, os.Stderr, tail)
	cmd.Run()
	published.Flush()
	o, ok = tail.outcome()
	live.finish(stem, o, ok)
	return o, ok, logPath, nil
}

// syncRepo refuses a dirty checkout (commits would sweep up stray changes) and pulls,
// replaying the runner's own unpushed commits on top.
func syncRepo(dir string) error {
	if out, err := git(dir, "status", "--porcelain"); err != nil {
		return err
	} else if out != "" {
		return fmt.Errorf("%s has uncommitted changes:\n%s", dir, out)
	}
	if _, err := git(dir, "rev-parse", "--abbrev-ref", "@{upstream}"); err != nil {
		return nil // no upstream (a local test checkout): nothing to pull
	}
	// directoryRenames=false: else git takes "everything in incoming/ moved to submissions/" as a renamed
	// directory, and would move (or conflict on) an entry added to incoming/ meanwhile.
	_, err := git(dir, "-c", "merge.directoryRenames=false", "pull", "-q", "--rebase")
	if err != nil {
		git(dir, "rebase", "--abort") // a real conflict: leave the checkout as it was
	}
	return err
}

// pushRepo pushes, after syncing with whatever was pushed while the entry was being scored.
func pushRepo(dir string) error {
	if err := syncRepo(dir); err != nil {
		return err
	}
	_, err := git(dir, "push", "-q")
	return err
}

// queued is an entry in incoming/ and the commit that added it (which leads to its PR).
type queued struct {
	rel, sha string
	added    int64
}

// pending lists incoming/<account>/<name>-<ver>.yaml, oldest first by the commit that added it.
func pending(repo string) ([]queued, error) {
	paths, err := filepath.Glob(filepath.Join(repo, "incoming", "*", "*.yaml"))
	if err != nil {
		return nil, err
	}
	var q []queued
	for _, p := range paths {
		rel, _ := filepath.Rel(repo, p)
		out, err := git(repo, "log", "--diff-filter=A", "--format=%H %ct", "--", rel)
		if err != nil {
			return nil, err
		}
		lines := strings.Split(out, "\n")
		f := strings.Fields(lines[len(lines)-1]) // the first add
		if len(f) != 2 {
			continue // not committed yet: not queued
		}
		t, _ := strconv.ParseInt(f[1], 10, 64)
		q = append(q, queued{rel, f[0], t})
	}
	sort.Slice(q, func(i, j int) bool {
		if q[i].added != q[j].added {
			return q[i].added < q[j].added
		}
		return q[i].rel < q[j].rel
	})
	return q, nil
}

func score(c config, e queued) error {
	stem := strings.TrimSuffix(strings.TrimPrefix(e.rel, "incoming/"), ".yaml") // <account>/<name>-<ver>
	log.Printf("scoring %s, sizes %s", e.rel, strings.Join(c.ladder(), ", "))
	pr, commentID := c.announce(e, stem, "")
	var steps []step // one per size tried
	for _, size := range c.ladder() {
		logName := time.Now().Format("20060102T150405") + "-" + strings.ReplaceAll(stem, "/", "_") + "-" + size + ".log"
		o, ok, logPath, err := c.runScore(stem+" "+size, logName, size, e.rel)
		if err != nil {
			return err
		}
		if !ok {
			c.report(pr, commentID, stem, append(steps, step{size, logName, Outcome{Outcome: "scorer error", Reason: "the scorer broke; the entry stays queued"}}))
			return fmt.Errorf("score.py gave no OUTCOME line at %s; entry left in incoming/, see %s", size, logPath)
		}
		log.Printf("%s %s: %s: %s", e.rel, size, o.Outcome, o.Reason)
		steps = append(steps, step{size, logName, o})
		if o.scored() {
			if err := copyFile(logPath, filepath.Join(c.results, o.Result, "score.log")); err != nil {
				return err
			}
			if err := commitResults(c, o); err != nil {
				return err
			}
		} else if len(steps) == 1 { // nothing scored at all: the failure record, from the run's own log if there is one
			tail := lastLines(logPath, 80)
			if o.Log != "" {
				tail = lastLines(o.Log, 80)
			}
			if err := c.recordFailure(e, stem, o, tail); err != nil {
				return err
			}
		}
		c.cleanRun(o)
		if o.Outcome != "ok" {
			break // the ladder stops at the first size that doesn't score ok
		}
	}
	if steps[0].o.scored() { // scored at one size at least: the entry is in the log of scored entries
		if err := move(c.repo, e.rel, "submissions", nil); err != nil {
			return err
		}
		var sz []string
		for _, st := range steps {
			sz = append(sz, st.size+" "+st.o.Outcome)
		}
		if _, err := git(c.repo, "commit", "-q", "-m", fmt.Sprintf("scored: %s: %s", stem, strings.Join(sz, ", "))); err != nil {
			return err
		}
	}
	if c.push {
		if steps[0].o.scored() {
			if err := pushRepo(c.results); err != nil {
				return err
			}
		}
		if err := pushRepo(c.repo); err != nil {
			return err
		}
	}
	c.report(pr, commentID, stem, steps) // after the push, so its links resolve
	return nil
}

// step is one size of the ladder and how it went.
type step struct {
	size, logName string
	o             Outcome
}

// recordFailure moves an entry that scored at no size to failed/, with the reason and the end of the log.
func (c config) recordFailure(e queued, stem string, o Outcome, tail []string) error {
	record := struct {
		Outcome
		Time    string   `json:"time"`
		LogTail []string `json:"log_tail"`
	}{o, time.Now().Format(time.RFC3339), tail}
	record.Log = "" // a path on the scoring host; the record is published
	record.Reason = c.redact.Replace(record.Reason)
	for i, l := range record.LogTail {
		record.LogTail[i] = c.redact.Replace(l)
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // "<repo>", not "\u003crepo\u003e": the record is read by people
	enc.SetIndent("", " ")
	enc.Encode(record)
	if err := move(c.repo, e.rel, "failed", bytes.TrimSpace(b.Bytes())); err != nil {
		return err
	}
	_, err := git(c.repo, "commit", "-q", "-m", fmt.Sprintf("failed: %s: %s", stem, o.Outcome))
	return err
}

// commitResults commits the new result, rebuilds the scoreboard and commits that.
func commitResults(c config, o Outcome) error {
	if _, err := git(c.results, "add", "--", o.Result); err != nil {
		return err
	}
	if _, err := git(c.results, "commit", "-q", "-m", o.Reason); err != nil {
		return err
	}
	cmd := exec.Command("./scoreboard.py", c.results)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = c.repo, scrubbedEnv(), os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("scoreboard: %w", err)
	}
	if _, err := git(c.results, "add", "-A"); err != nil {
		return err
	}
	if out, _ := git(c.results, "status", "--porcelain"); out == "" {
		return nil
	}
	_, err := git(c.results, "commit", "-q", "-m", "scoreboard: "+o.Result)
	return err
}

// move git-mvs incoming/<acct>/<stem>.yaml and .env.yml to <to>/<acct>/, plus an outcome file if given.
func move(repo, entry, to string, outcome []byte) error {
	dst := filepath.Join(to, strings.TrimPrefix(entry, "incoming/"))
	if err := os.MkdirAll(filepath.Join(repo, filepath.Dir(dst)), 0o755); err != nil {
		return err
	}
	for _, sfx := range []string{".yaml", ".env.yml"} {
		src, d := strings.TrimSuffix(entry, ".yaml")+sfx, strings.TrimSuffix(dst, ".yaml")+sfx
		if _, err := os.Stat(filepath.Join(repo, src)); errors.Is(err, os.ErrNotExist) {
			continue // a rejected entry may lack its env file
		}
		if _, err := git(repo, "mv", src, d); err != nil {
			return err
		}
	}
	os.Remove(filepath.Join(repo, filepath.Dir(entry))) // the account's incoming dir, if now empty
	if outcome == nil {
		return nil
	}
	f := strings.TrimSuffix(dst, ".yaml") + ".outcome.json"
	if err := os.WriteFile(filepath.Join(repo, f), append(outcome, '\n'), 0o644); err != nil {
		return err
	}
	_, err := git(repo, "add", "--", f)
	return err
}

// scrubbedEnv is the environment for score.py and scoreboard.py: without the token, which would
// otherwise reach the setup step that builds a submission's env with network on.
func scrubbedEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GH_TOKEN=") && !strings.HasPrefix(kv, "GITHUB_TOKEN=") {
			env = append(env, kv)
		}
	}
	return env
}

func git(dir string, args ...string) (string, error) {
	pre := []string{"-C", dir}
	cmd := exec.Command("git")
	cmd.Env = scrubbedEnv()
	if token != "" { // through a credential helper reading the env: never on the command line or in a URL
		pre = append(pre, "-c", "credential.helper=", "-c",
			`credential.helper=!f() { echo username=x-access-token; echo "password=$GH_TOKEN"; }; f`)
		cmd.Env = append(cmd.Env, "GH_TOKEN="+token)
	}
	if gitName != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+gitName, "GIT_COMMITTER_NAME="+gitName)
	}
	if gitEmail != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_EMAIL="+gitEmail, "GIT_COMMITTER_EMAIL="+gitEmail)
	}
	cmd.Args = append(cmd.Args, append(pre, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

// redactWriter writes whole lines through the replacer, so a path split across writes still matches.
type redactWriter struct {
	w   io.Writer
	r   *strings.Replacer
	buf []byte
}

func (d *redactWriter) Write(p []byte) (int, error) {
	d.buf = append(d.buf, p...)
	if i := bytes.LastIndexByte(d.buf, '\n'); i >= 0 {
		if _, err := io.WriteString(d.w, d.r.Replace(string(d.buf[:i+1]))); err != nil {
			return 0, err
		}
		d.buf = append(d.buf[:0], d.buf[i+1:]...)
	}
	return len(p), nil
}

// Flush writes a last line that had no newline.
func (d *redactWriter) Flush() {
	io.WriteString(d.w, d.r.Replace(string(d.buf)))
	d.buf = d.buf[:0]
}

// tailWriter keeps the last max lines written to it, for the OUTCOME line and failure records.
type tailWriter struct {
	max     int
	lines   []string
	partial string
}

func (t *tailWriter) Write(p []byte) (int, error) {
	s := t.partial + string(p)
	parts := strings.Split(s, "\n")
	t.partial = parts[len(parts)-1]
	for _, l := range parts[:len(parts)-1] {
		t.lines = append(t.lines, l)
		if len(t.lines) > t.max {
			t.lines = t.lines[1:]
		}
	}
	return len(p), nil
}

// outcome is the last OUTCOME line seen.
func (t *tailWriter) outcome() (Outcome, bool) {
	var o Outcome
	for i := len(t.lines) - 1; i >= 0; i-- {
		if rest, found := strings.CutPrefix(t.lines[i], "OUTCOME "); found {
			return o, json.Unmarshal([]byte(rest), &o) == nil && o.Outcome != ""
		}
	}
	return o, false
}

func lastLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	t := &tailWriter{max: n}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		t.Write([]byte(sc.Text() + "\n"))
	}
	return t.lines
}
