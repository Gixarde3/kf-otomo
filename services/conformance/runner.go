package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Scenario is one scripted check of an SDK against the stack.
type Scenario struct {
	Name        string
	Description string
	// Needs lists the adapter commands the scenario sends. An adapter that does not list one of
	// them in its hello gets SKIP, not FAIL: a partial SDK can still prove what it has.
	Needs []string
	Run   func(t *T)
}

// Outcome of one scenario.
type Outcome string

const (
	Pass Outcome = "pass"
	Fail Outcome = "fail"
	Skip Outcome = "skip"
)

// Result is one scenario's line in the report.
type Result struct {
	Scenario string        `json:"scenario"`
	Outcome  Outcome       `json:"outcome"`
	Reason   string        `json:"reason,omitempty"`
	Checks   []string      `json:"checks"`
	Duration time.Duration `json:"duration_ns"`
}

// Report is the whole run.
type Report struct {
	SDK      string   `json:"sdk"`
	Version  string   `json:"version"`
	Protocol int      `json:"protocol"`
	Results  []Result `json:"results"`
	Passed   int      `json:"passed"`
	Failed   int      `json:"failed"`
	Skipped  int      `json:"skipped"`
}

// failNow unwinds a scenario after a failed check.
type failNow struct{ msg string }

// T is the context a scenario runs in.
type T struct {
	stack    *Stack
	env      *Env
	argv     []string
	log      io.Writer
	name     string
	checks   []string
	adapters []*Adapter
	cleanups []func()
	seq      int
}

// Env is what every scenario shares: the published release and the staff credentials.
type Env struct {
	Release *Release
}

// Fatalf fails the scenario now.
func (t *T) Fatalf(format string, args ...any) {
	panic(failNow{fmt.Sprintf(format, args...)})
}

// Check records a passed check, or fails the scenario with its description.
func (t *T) Check(ok bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if !ok {
		t.Fatalf("%s", msg)
	}
	t.checks = append(t.checks, msg)
	fmt.Fprintf(t.log, "  ok   %s\n", msg)
}

// Logf writes to the transcript.
func (t *T) Logf(format string, args ...any) {
	fmt.Fprintf(t.log, "  ...  "+format+"\n", args...)
}

// Cleanup registers f to run after the scenario, last registered first.
func (t *T) Cleanup(f func()) { t.cleanups = append(t.cleanups, f) }

// Client starts a fresh adapter (a new install with its own data directory) and initialises it
// for platform.
func (t *T) Client(platform string) *Adapter {
	t.seq++
	name := fmt.Sprintf("%s-%d", t.name, t.seq)
	a, err := StartAdapter(name, t.argv, t.log)
	if err != nil {
		t.Fatalf("start adapter %s: %v", name, err)
	}
	t.adapters = append(t.adapters, a)
	dir := filepath.Join(t.stack.WorkDir, "adapters", fmt.Sprintf("%s-%d", name, time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("data dir: %v", err)
	}
	t.OK(a, "init", map[string]any{
		"base_url": t.stack.Gateway, "platform": platform, "client_version": "1.0.0",
		"channel": t.stack.Channel, "data_dir": dir,
	})
	return a
}

// OK sends a command that must succeed and decodes its result into a generic map.
func (t *T) OK(a *Adapter, cmd string, args map[string]any) map[string]any {
	var out map[string]any
	t.OKInto(a, cmd, args, &out)
	return out
}

// OKInto sends a command that must succeed and decodes its result into v.
func (t *T) OKInto(a *Adapter, cmd string, args map[string]any, v any) {
	raw, aerr, err := a.Call(cmd, args, commandTimeout(cmd, args))
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	if aerr != nil {
		t.Fatalf("%s failed: %v", cmd, aerr)
	}
	if v != nil {
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatalf("%s: result does not have the documented shape: %v (%s)", cmd, err, truncate(string(raw), 300))
		}
	}
}

// Refused sends a command that must fail, and returns its error object.
func (t *T) Refused(a *Adapter, cmd string, args map[string]any) *AdapterError {
	raw, aerr, err := a.Call(cmd, args, commandTimeout(cmd, args))
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	if aerr == nil {
		t.Fatalf("%s succeeded (%s), but it must be refused", cmd, truncate(string(raw), 300))
	}
	return aerr
}

// Try sends a command and returns either result.
func (t *T) Try(a *Adapter, cmd string, args map[string]any) (json.RawMessage, *AdapterError) {
	raw, aerr, err := a.Call(cmd, args, commandTimeout(cmd, args))
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return raw, aerr
}

// commandTimeout is how long the runner waits for one answer: a long poll's own timeout plus
// headroom, otherwise 60 s, which covers an SDK's own retries.
func commandTimeout(cmd string, args map[string]any) time.Duration {
	if ms, ok := args["timeout_ms"].(int); ok {
		return time.Duration(ms)*time.Millisecond + 15*time.Second
	}
	return 60 * time.Second
}

// DeviceID returns a fresh device id with the documented shape: 32 random bytes, base64url
// without padding.
func DeviceID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Nonce returns a short random string for keys and probes.
func Nonce() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (t *T) finish() {
	for i := len(t.cleanups) - 1; i >= 0; i-- {
		func() {
			defer func() { _ = recover() }()
			t.cleanups[i]()
		}()
	}
	for _, a := range t.adapters {
		a.Close()
	}
}

// runScenario runs one scenario and turns a panic into its result.
func runScenario(s Scenario, stack *Stack, env *Env, argv []string, hello Hello, logw io.Writer) (res Result) {
	res = Result{Scenario: s.Name, Checks: []string{}}
	start := time.Now()
	defer func() { res.Duration = time.Since(start) }()
	supported := map[string]bool{}
	for _, c := range hello.Commands {
		supported[c] = true
	}
	var missing []string
	for _, c := range s.Needs {
		if !supported[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		res.Outcome, res.Reason = Skip, "the adapter does not implement "+strings.Join(missing, ", ")
		return res
	}
	t := &T{stack: stack, env: env, argv: argv, log: logw, name: s.Name}
	defer func() {
		t.finish()
		res.Checks = t.checks
		if r := recover(); r != nil {
			res.Outcome = Fail
			if f, ok := r.(failNow); ok {
				res.Reason = f.msg
			} else {
				res.Reason = fmt.Sprintf("runner panic: %v", r)
			}
			fmt.Fprintf(logw, "  FAIL %s\n", res.Reason)
			return
		}
		res.Outcome = Pass
	}()
	s.Run(t)
	return res
}

// prepareCmd is the `prepare` subcommand: one publish, for a stack whose services need content
// before they start (the economy refuses to start on a release with none of its rules).
func prepareCmd(args []string) error {
	fs := flag.NewFlagSet("prepare", flag.ContinueOnError)
	stackFile := fs.String("stack", "", "stack file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stack, err := LoadStack(*stackFile)
	if err != nil {
		return err
	}
	rel, err := Prepare(stack, os.Stderr)
	if err != nil {
		return err
	}
	fmt.Printf("conformance: published release %d on %s\n", rel.ID, stack.Channel)
	return nil
}

// run is the `run` subcommand.
func run(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	stackFile := fs.String("stack", "", "stack file (KEY=VALUE lines; ci/conformance/run-local.sh writes one)")
	only := fs.String("scenarios", "", "comma-separated scenarios to run (default: all)")
	logFile := fs.String("log", "", "write the transcript here instead of stderr")
	reportFile := fs.String("report", "", "write the JSON report here")
	list := fs.Bool("list", false, "list the scenarios and exit")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: conformance run -stack <file> [-scenarios a,b] [-log f] [-report f] -- <adapter command...>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *list {
		for _, s := range Scenarios() {
			fmt.Printf("%-12s %s\n", s.Name, s.Description)
		}
		return nil
	}
	argv := fs.Args()
	if *stackFile == "" || len(argv) == 0 {
		fs.Usage()
		return errors.New("-stack and an adapter command are required")
	}
	stack, err := LoadStack(*stackFile)
	if err != nil {
		return err
	}
	var logw io.Writer = os.Stderr
	if *logFile != "" {
		f, err := os.Create(*logFile)
		if err != nil {
			return err
		}
		defer f.Close()
		logw = f
	}

	selected := Scenarios()
	if *only != "" {
		want := map[string]bool{}
		for _, n := range strings.Split(*only, ",") {
			want[strings.TrimSpace(n)] = true
		}
		var keep []Scenario
		for _, s := range selected {
			if want[s.Name] {
				keep = append(keep, s)
				delete(want, s.Name)
			}
		}
		if len(want) > 0 {
			var unknown []string
			for n := range want {
				unknown = append(unknown, n)
			}
			sort.Strings(unknown)
			return fmt.Errorf("unknown scenario(s): %s", strings.Join(unknown, ", "))
		}
		selected = keep
	}

	probe, err := StartAdapter("hello", argv, logw)
	if err != nil {
		return fmt.Errorf("the adapter did not start: %w", err)
	}
	hello := probe.Hello
	probe.Close()
	fmt.Printf("conformance: %s %s (protocol %d) against %s\n", hello.SDK, hello.Version, hello.Protocol, stack.Gateway)

	env := &Env{}
	fmt.Fprintln(logw, "== prepare: publish the conformance release")
	rel, err := Prepare(stack, logw)
	if err != nil {
		return fmt.Errorf("prepare the stack: %w", err)
	}
	env.Release = rel
	fmt.Printf("conformance: published release %d on %s\n", rel.ID, stack.Channel)

	report := Report{SDK: hello.SDK, Version: hello.Version, Protocol: hello.Protocol}
	for _, s := range selected {
		fmt.Fprintf(logw, "== %s: %s\n", s.Name, s.Description)
		r := runScenario(s, stack, env, argv, hello, logw)
		report.Results = append(report.Results, r)
		switch r.Outcome {
		case Pass:
			report.Passed++
			fmt.Printf("  PASS  %-12s (%d checks, %.1fs)\n", r.Scenario, len(r.Checks), r.Duration.Seconds())
		case Skip:
			report.Skipped++
			fmt.Printf("  SKIP  %-12s %s\n", r.Scenario, r.Reason)
		default:
			report.Failed++
			fmt.Printf("  FAIL  %-12s %s\n", r.Scenario, r.Reason)
		}
	}
	fmt.Printf("conformance: %d passed, %d failed, %d skipped\n", report.Passed, report.Failed, report.Skipped)
	if *reportFile != "" {
		raw, _ := json.MarshalIndent(report, "", "  ")
		if err := os.WriteFile(*reportFile, append(raw, '\n'), 0o644); err != nil {
			return err
		}
	}
	if report.Failed > 0 {
		return fmt.Errorf("%d scenario(s) failed", report.Failed)
	}
	return nil
}
