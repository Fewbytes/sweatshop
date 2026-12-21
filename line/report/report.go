// Package report turns a witness check run into a JUnit XML report and a
// rendered HTML page for the object store, and records the run's duration,
// statistics and per-test results in the master database (see design-docs/assembly-line-spec.md,
// storage table).
//
// Both destinations are interfaces: the object store (S3, MinIO, R2; the
// filesystem in dev) and the run database (Turso in v1). Reporting is
// best-effort for the caller: a failed upload never changes a verdict.
package report

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Check is the outcome of one required check.
type Check struct {
	Name       string
	Command    string
	ExitCode   int
	Duration   time.Duration
	EvidenceID string
	StartedAt  time.Time
	FinishedAt time.Time
	// Stages is where the check's time went: the stages its command reported
	// (see StageTimingsFile), or one stage covering the whole command.
	Stages []Stage
	Output string       // evidence log, included in the failure body
	Tests  []TestResult // per-test results parsed from the check's `go test -json` or JUnit XML output
}

// TestOutcome is how one test ended.
type TestOutcome string

const (
	TestPassed  TestOutcome = "pass"
	TestFailed  TestOutcome = "fail"
	TestSkipped TestOutcome = "skip"
)

// TestResult is one test of one package, as reported by `go test -json` or a JUnit XML report.
type TestResult struct {
	Package  string
	Name     string
	Outcome  TestOutcome
	Duration time.Duration
}

// RunOutcome separates a run that judged the commit from one that could not:
// an infra run (container, timeout, cord) says nothing about any test.
type RunOutcome string

const (
	RunPassed RunOutcome = "passed"
	RunFailed RunOutcome = "failed"
	RunInfra  RunOutcome = "infra"
)

// Run is one witness run over a commit.
type Run struct {
	Commit  string
	Tree    string
	Role    string
	AgentID string
	Runner  string
	// QueuedAt is when the request that ran the checks began waiting for the
	// check slot; Holder is what kind of request it was.
	QueuedAt   time.Time
	Holder     Holder
	StartedAt  time.Time
	FinishedAt time.Time
	Checks     []Check
	// Cut is the check an infra run was running when it was cut short; nil when
	// the run ended between checks.
	Cut *CutCheck
	// Infra is why the run could not judge the commit ("" when it did).
	Infra string
}

func (r Run) Passed() bool {
	if r.Infra != "" {
		return false
	}
	for _, c := range r.Checks {
		if c.ExitCode != 0 {
			return false
		}
	}
	return true
}

func (r Run) Duration() time.Duration { return r.FinishedAt.Sub(r.StartedAt) }

func (r Run) Outcome() RunOutcome {
	switch {
	case r.Infra != "":
		return RunInfra
	case r.Passed():
		return RunPassed
	}
	return RunFailed
}

// ID names the run in the stores; it is unique per commit and finish time.
func (r Run) ID() string { return fmt.Sprintf("%s/%d", r.Commit, r.FinishedAt.UTC().UnixNano()) }

// Stats is the row saved to the run database for Kaizen and andon workers.
type Stats struct {
	RunID      string `json:"run_id,omitempty"` // joins TestRow.RunID; "" on rows saved before per-test results
	Commit     string
	Tree       string
	Role       string
	AgentID    string
	Runner     string
	StartedAt  time.Time
	DurationMS int64
	Checks     int
	Failures   int
	Passed     bool
	Outcome    RunOutcome `json:"outcome,omitempty"` // "" on rows saved before infra runs were recorded; see Result
	ReportKey  string     // object-store key of the XML report
	HTMLKey    string     // object-store key of the HTML report
}

// Result is the run's outcome, derived from Passed for rows saved before
// Outcome existed.
func (s Stats) Result() RunOutcome {
	switch {
	case s.Outcome != "":
		return s.Outcome
	case s.Passed:
		return RunPassed
	}
	return RunFailed
}

// TestRow is one test result of one run, as saved to the test store.
type TestRow struct {
	RunID      string      `json:"run_id"`
	Commit     string      `json:"commit"`
	Tree       string      `json:"tree"`
	Role       string      `json:"role"`
	StartedAt  time.Time   `json:"started_at"`
	Check      string      `json:"check"`
	Package    string      `json:"package"`
	Test       string      `json:"test"`
	Outcome    TestOutcome `json:"outcome"`
	DurationMS int64       `json:"duration_ms"`
}

// CheckRow is one check of one run that judged its commit, as saved to the
// check store. Infra runs save none: their exit codes say nothing about the commit.
type CheckRow struct {
	RunID      string    `json:"run_id"`
	Commit     string    `json:"commit"`
	Tree       string    `json:"tree"`
	Role       string    `json:"role"`
	StartedAt  time.Time `json:"started_at"`
	Check      string    `json:"check"`
	ExitCode   int       `json:"exit_code"`
	DurationMS int64     `json:"duration_ms"`
}

// ObjectStore holds report blobs.
type ObjectStore interface {
	Put(ctx context.Context, key, contentType string, data []byte) error
}

// ObjectReader is the read-only side of an object store: what the line lets
// the viceroy see of the reports bucket. It has no write or delete method, so
// a holder of an ObjectReader cannot modify the bucket.
type ObjectReader interface {
	// List returns the keys under prefix, sorted.
	List(ctx context.Context, prefix string) ([]string, error)
	// Get returns the object at key, at most MaxObjectBytes; a missing key
	// wraps ErrObjectNotFound.
	Get(ctx context.Context, key string) ([]byte, error)
}

// ObjectPresigner mints time-limited read-only links to objects, so the
// viceroy can hand the king a report without the line relaying its bytes or
// any bucket credential leaving the line. The filesystem dev store cannot.
type ObjectPresigner interface {
	// PresignGet returns a URL that serves the object at key until ttl passes.
	PresignGet(key string, ttl time.Duration) (string, error)
}

// MaxObjectBytes bounds what Get returns, so one huge object cannot exhaust
// the line's memory when relayed to a station.
const MaxObjectBytes = 8 << 20

// ErrObjectNotFound is wrapped by Get when the key does not exist.
var ErrObjectNotFound = errors.New("object not found")

// RunStore saves run duration and statistics to the master database.
type RunStore interface {
	RecordRun(ctx context.Context, s Stats) error
}

// CheckStore saves per-check results to the master database.
type CheckStore interface {
	RecordChecks(ctx context.Context, rows []CheckRow) error
}

// TestStore saves per-test results to the master database.
type TestStore interface {
	RecordTests(ctx context.Context, rows []TestRow) error
}

type testsuites struct {
	XMLName  xml.Name    `xml:"testsuites"`
	Tests    int         `xml:"tests,attr"`
	Failures int         `xml:"failures,attr"`
	Time     string      `xml:"time,attr"`
	Suite    []testsuite `xml:"testsuite"`
}

type testsuite struct {
	Name      string     `xml:"name,attr"`
	Tests     int        `xml:"tests,attr"`
	Failures  int        `xml:"failures,attr"`
	Errors    int        `xml:"errors,attr"`
	Time      string     `xml:"time,attr"`
	Timestamp string     `xml:"timestamp,attr"`
	Cases     []testcase `xml:"testcase"`
}

type testcase struct {
	Name      string    `xml:"name,attr"`
	ClassName string    `xml:"classname,attr"`
	Time      string    `xml:"time,attr"`
	Failure   *failure  `xml:"failure,omitempty"`
	Error     *failure  `xml:"error,omitempty"`
	Skipped   *struct{} `xml:"skipped,omitempty"`
	SystemOut string    `xml:"system-out,omitempty"`
}

type failure struct {
	Message string `xml:"message,attr"`
	Body    string `xml:",chardata"`
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.3f", d.Seconds()) }

// JUnitXML renders the run as JUnit XML: one testcase per check in the first
// suite, then one suite per check that reported tests, one testcase per test.
// A run that could not judge the commit carries an <error> testcase, which
// JUnit consumers tell apart from a <failure>.
func JUnitXML(r Run) ([]byte, error) {
	suite := testsuite{
		Name: r.Commit, Tests: len(r.Checks), Time: seconds(r.Duration()),
		Timestamp: r.StartedAt.UTC().Format(time.RFC3339),
	}
	for _, c := range r.Checks {
		tc := testcase{Name: c.Name, ClassName: "checks", Time: seconds(c.Duration)}
		if c.ExitCode != 0 {
			suite.Failures++
			tc.Failure = &failure{Message: fmt.Sprintf("%s exited %d", c.Command, c.ExitCode), Body: xmlSafe(c.Output)}
		}
		suite.Cases = append(suite.Cases, tc)
	}
	if r.Infra != "" {
		suite.Tests++
		suite.Errors++
		suite.Cases = append(suite.Cases, testcase{Name: "infrastructure", ClassName: "checks", Time: "0.000",
			Error: &failure{Message: "run could not judge the commit", Body: xmlSafe(r.Infra)}})
	}
	doc := testsuites{Tests: suite.Tests, Failures: suite.Failures, Time: suite.Time, Suite: []testsuite{suite}}
	for _, c := range r.Checks {
		if len(c.Tests) == 0 {
			continue
		}
		ts := testsuite{Name: c.Name + " tests", Tests: len(c.Tests), Timestamp: suite.Timestamp}
		var total time.Duration
		for _, t := range c.Tests {
			total += t.Duration
			tc := testcase{Name: t.Name, ClassName: t.Package, Time: seconds(t.Duration)}
			switch t.Outcome {
			case TestFailed:
				ts.Failures++
				tc.Failure = &failure{Message: t.Package + " " + t.Name + " failed"}
			case TestSkipped:
				tc.Skipped = &struct{}{}
			}
			ts.Cases = append(ts.Cases, tc)
		}
		ts.Time = seconds(total)
		doc.Suite = append(doc.Suite, ts)
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), append(out, '\n')...), nil
}

// xmlSafe drops characters XML 1.0 cannot carry (check logs are raw output).
func xmlSafe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r', r >= 0x20 && r <= 0xD7FF, r >= 0xE000 && r <= 0xFFFD, r >= 0x10000:
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, "�"))
}

// HTML renders the run as a self-contained page.
func HTML(r Run) []byte {
	var b strings.Builder
	verdict := "PASSED"
	if !r.Passed() {
		verdict = "FAILED"
	}
	fmt.Fprintf(&b, "<!doctype html>\n<html><head><meta charset=\"utf-8\"><title>%s %s</title></head><body>\n",
		html.EscapeString(shortCommit(r.Commit)), verdict)
	fmt.Fprintf(&b, "<h1>%s: %s</h1>\n", html.EscapeString(r.Commit), verdict)
	fmt.Fprintf(&b, "<p>runner %s, duration %s</p>\n<table border=\"1\"><tr><th>check</th><th>exit</th><th>seconds</th></tr>\n",
		html.EscapeString(r.Runner), seconds(r.Duration()))
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%d</td><td>%s</td></tr>\n", html.EscapeString(c.Name), c.ExitCode, seconds(c.Duration))
	}
	b.WriteString("</table>\n")
	for _, c := range r.Checks {
		if c.ExitCode != 0 {
			fmt.Fprintf(&b, "<h2>%s</h2>\n<pre>%s</pre>\n", html.EscapeString(c.Name), html.EscapeString(c.Output))
		}
	}
	b.WriteString("</body></html>\n")
	return []byte(b.String())
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}

// Reporter publishes a run to the object store and records its statistics.
type Reporter struct {
	Objects ObjectStore
	Runs    RunStore
	Tests   TestStore
	Checks  CheckStore
	// CheckRuns records every check execution, timed-out ones included.
	CheckRuns CheckRunStore
}

// Publish uploads the XML and HTML reports (keyed by commit and finish time so
// repeated runs of one commit do not overwrite each other), then records the
// run. It tries every step and returns the joined errors.
func (p Reporter) Publish(ctx context.Context, r Run) error {
	prefix := "reports/" + r.ID()
	stats := Stats{
		RunID: r.ID(), Outcome: r.Outcome(), Commit: r.Commit, Tree: r.Tree, Role: r.Role, AgentID: r.AgentID, Runner: r.Runner,
		StartedAt: r.StartedAt.UTC(), DurationMS: r.Duration().Milliseconds(),
		Checks: len(r.Checks), Passed: r.Passed(),
	}
	for _, c := range r.Checks {
		if c.ExitCode != 0 {
			stats.Failures++
		}
	}
	var errs []error
	if p.Tests != nil {
		if err := p.Tests.RecordTests(ctx, testRows(r)); err != nil {
			errs = append(errs, fmt.Errorf("record tests: %w", err))
		}
	}
	if p.Checks != nil {
		if err := p.Checks.RecordChecks(ctx, checkRows(r)); err != nil {
			errs = append(errs, fmt.Errorf("record checks: %w", err))
		}
	}
	if p.CheckRuns != nil {
		if err := p.CheckRuns.RecordCheckRuns(ctx, checkRunRows(r)); err != nil {
			errs = append(errs, fmt.Errorf("record check runs: %w", err))
		}
	}
	if p.Objects != nil {
		if xmlData, err := JUnitXML(r); err != nil {
			errs = append(errs, err)
		} else if err := p.Objects.Put(ctx, prefix+"/junit.xml", "application/xml", xmlData); err != nil {
			errs = append(errs, fmt.Errorf("put junit report: %w", err))
		} else {
			stats.ReportKey = prefix + "/junit.xml"
		}
		if err := p.Objects.Put(ctx, prefix+"/report.html", "text/html; charset=utf-8", HTML(r)); err != nil {
			errs = append(errs, fmt.Errorf("put html report: %w", err))
		} else {
			stats.HTMLKey = prefix + "/report.html"
		}
	}
	if p.Runs != nil {
		if err := p.Runs.RecordRun(ctx, stats); err != nil {
			errs = append(errs, fmt.Errorf("record run: %w", err))
		}
	}
	return errors.Join(errs...)
}

// FSStore is the dev object store: keys are paths under Root.
type FSStore struct{ Root string }

func (s FSStore) Put(_ context.Context, key, _ string, data []byte) error {
	path, err := s.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// path is the file for key; keys that would leave Root are rejected.
func (s FSStore) path(key string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(key))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	return filepath.Join(s.Root, clean), nil
}

func (s FSStore) Get(_ context.Context, key string) ([]byte, error) {
	path, err := s.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("get %s: %w", key, ErrObjectNotFound)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxObjectBytes+1))
}

func (s FSStore) List(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	err := filepath.WalkDir(s.Root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == s.Root {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(s.Root, p)
		if err != nil {
			return err
		}
		if key := filepath.ToSlash(rel); strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
		return nil
	})
	return keys, err
}

func checkRows(r Run) []CheckRow {
	if r.Infra != "" {
		return nil
	}
	rows := make([]CheckRow, 0, len(r.Checks))
	for _, c := range r.Checks {
		rows = append(rows, CheckRow{
			RunID: r.ID(), Commit: r.Commit, Tree: r.Tree, Role: r.Role, StartedAt: r.StartedAt.UTC(),
			Check: c.Name, ExitCode: c.ExitCode, DurationMS: c.Duration.Milliseconds(),
		})
	}
	return rows
}

func testRows(r Run) []TestRow {
	var rows []TestRow
	for _, c := range r.Checks {
		for _, t := range c.Tests {
			rows = append(rows, TestRow{
				RunID: r.ID(), Commit: r.Commit, Tree: r.Tree, Role: r.Role, StartedAt: r.StartedAt.UTC(),
				Check: c.Name, Package: t.Package, Test: t.Name, Outcome: t.Outcome, DurationMS: t.Duration.Milliseconds(),
			})
		}
	}
	return rows
}

// ReadJSONL returns the runs in a legacy runs.jsonl, oldest first, for the
// one-time import into the line database. A missing file is no runs; a torn or
// malformed line is skipped.
func ReadJSONL(path string) ([]Stats, error) { return readJSONL[Stats](path) }

// ReadTestsJSONL returns the test results in a legacy tests.jsonl, oldest
// first, with the same tolerance as ReadJSONL.
func ReadTestsJSONL(path string) ([]TestRow, error) { return readJSONL[TestRow](path) }

func readJSONL[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []T
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var row T
		if json.Unmarshal(sc.Bytes(), &row) == nil {
			out = append(out, row)
		}
	}
	return out, sc.Err()
}
