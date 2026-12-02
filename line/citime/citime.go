// Package citime judges CI speed and steadiness for kaizen: per line and per
// check it computes p50, p95, max, the p95/p50 spread, the trend against the
// previous window and the headroom under the check timeout, compares them with
// the constitution's targets, and drafts one card per missed target. A card
// never asks to weaken a check; the speed-ups it lists keep the same checks
// passing.
package citime

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/cistats"
	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/report"
)

// LineSubject names the whole-run subject; checks are named by their check.
const LineSubject = "line"

// MinRuns is how many runs a window needs before a missed target counts. Fewer
// runs make a percentile one sample, and a card filed on it would be noise.
const MinRuns = 5

// Cause is why a target was missed. One open card per cause stands on the line.
type Cause string

const (
	CauseSlowMedian      Cause = "slow-median"      // p50 over the target
	CauseErratic         Cause = "erratic"          // p95/p50 over the target
	CauseTimeoutHeadroom Cause = "timeout-headroom" // p95 too close to the timeout, or runs timed out
)

// Causes lists every cause, in the order findings are reported.
var Causes = []Cause{CauseSlowMedian, CauseErratic, CauseTimeoutHeadroom}

// LabelPrefix starts the cause label of a ci-time card; Label is the label all
// of them carry.
const (
	Label       = "ci-time"
	LabelPrefix = "ci-time:"
)

// CauseLabel is the card label that marks the open card for cause.
func CauseLabel(c Cause) string { return LabelPrefix + string(c) }

// Targets are the limits a window is held to.
type Targets struct {
	P50          time.Duration
	Spread       float64 // p95 / p50
	TimeoutShare float64 // p95 / check timeout
	Timeout      time.Duration
}

// TargetsFrom reads the targets from the constitution, with defaults applied.
func TargetsFrom(c constitution.Constitution) Targets {
	return Targets{P50: c.CITime.P50Duration(), Spread: c.CITime.SpreadLimit(),
		TimeoutShare: c.CITime.TimeoutShareLimit(), Timeout: c.Checks.TimeoutDuration()}
}

// Window is one subject's CI time over one span.
type Window struct {
	Runs        int                    `json:"runs"`
	P50         time.Duration          `json:"p50"`
	P95         time.Duration          `json:"p95"`
	Max         time.Duration          `json:"max"`
	InfraShare  float64                `json:"infra_share"`          // infra or cut-short runs / runs
	TimeoutRuns int                    `json:"timeout_runs"`         // checks only: executions that hit the timeout
	QueueP95    time.Duration          `json:"queue_p95"`            // checks only: wait for the check slot
	Stages      []cistats.StageSummary `json:"stages,omitempty"`     // checks only, slowest first
	SlowTests   []cistats.TestDuration `json:"slow_tests,omitempty"` // line only, slowest first
}

// Spread is p95/p50; 0 when there is no median.
func (w Window) Spread() float64 {
	if w.P50 <= 0 {
		return 0
	}
	return float64(w.P95) / float64(w.P50)
}

// Subject is the line or one check, over the current and the previous window.
type Subject struct {
	Name     string `json:"name"`
	Current  Window `json:"current"`
	Previous Window `json:"previous"`
}

// Finding is one missed target: the cause and the subjects that miss it.
type Finding struct {
	Cause    Cause    `json:"cause"`
	Subjects []string `json:"subjects"`
}

// Report is the CI-time signal of one window.
type Report struct {
	Window   time.Duration `json:"window"`
	Targets  Targets       `json:"targets"`
	Subjects []Subject     `json:"subjects"`
	Findings []Finding     `json:"findings"`
}

// Input is the stored history Assess reads.
type Input struct {
	Now       time.Time
	Window    time.Duration
	Targets   Targets
	Runs      []report.Stats
	Tests     []report.TestRow
	Checks    []report.CheckRow
	CheckRuns []report.CheckRunRow
}

// Assess measures the window ending at in.Now against the one before it and
// lists the missed targets. Subjects are the line, then the checks by name.
func Assess(in Input) Report {
	cur, prev := span{in.Now.Add(-in.Window), in.Now}, span{in.Now.Add(-2 * in.Window), in.Now.Add(-in.Window)}
	byName := map[string]*Subject{}
	subject := func(name string) *Subject {
		if byName[name] == nil {
			byName[name] = &Subject{Name: name}
		}
		return byName[name]
	}
	for _, w := range []struct {
		s   span
		set func(*Subject) *Window
	}{{cur, func(s *Subject) *Window { return &s.Current }}, {prev, func(s *Subject) *Window { return &s.Previous }}} {
		*w.set(subject(LineSubject)) = lineWindow(in, w.s)
		filter := cistats.CheckFilter{Since: w.s.from}
		rows := inSpan(in.Checks, w.s, func(r report.CheckRow) time.Time { return r.StartedAt })
		runs := inSpan(in.CheckRuns, w.s, func(r report.CheckRunRow) time.Time { return r.StartedAt })
		for _, c := range cistats.WithTimings(cistats.ComputeChecks(rows, filter), runs, filter) {
			*w.set(subject(c.Check)) = checkWindow(c)
		}
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		if n != LineSubject {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	r := Report{Window: in.Window, Targets: in.Targets, Findings: []Finding{}}
	for _, n := range append([]string{LineSubject}, names...) {
		r.Subjects = append(r.Subjects, *byName[n])
	}
	for _, cause := range Causes {
		var missed []string
		for _, s := range r.Subjects {
			if s.Current.Runs >= MinRuns && misses(cause, s.Current, in.Targets) {
				missed = append(missed, s.Name)
			}
		}
		if len(missed) > 0 {
			r.Findings = append(r.Findings, Finding{Cause: cause, Subjects: missed})
		}
	}
	return r
}

type span struct{ from, to time.Time }

func inSpan[T any](rows []T, s span, started func(T) time.Time) []T {
	var out []T
	for _, r := range rows {
		if t := started(r); !t.Before(s.from) && t.Before(s.to) {
			out = append(out, r)
		}
	}
	return out
}

func lineWindow(in Input, s span) Window {
	runs := inSpan(in.Runs, s, func(r report.Stats) time.Time { return r.StartedAt })
	tests := inSpan(in.Tests, s, func(t report.TestRow) time.Time { return t.StartedAt })
	sum := cistats.Compute(runs, tests, s.from)
	w := Window{Runs: sum.Runs, P50: millis(sum.DurationP50MS), P95: millis(sum.DurationP95MS), Max: millis(sum.DurationMaxMS),
		SlowTests: sum.SlowestTests}
	if sum.Runs > 0 {
		w.InfraShare = float64(sum.Infra) / float64(sum.Runs)
	}
	return w
}

// checkWindow prefers the execution timings, which include the runs that timed
// out or were cut short, over the durations of the runs that finished.
func checkWindow(c cistats.CheckSummary) Window {
	w := Window{Runs: c.Runs, P50: millis(c.DurationP50MS), P95: millis(c.DurationP95MS), Max: millis(c.DurationMaxMS)}
	if c.Executions > 0 {
		w = Window{Runs: c.Executions, P50: millis(c.RunP50MS), P95: millis(c.RunP95MS), Max: millis(c.RunMaxMS),
			InfraShare: float64(c.InfraCut) / float64(c.Executions), TimeoutRuns: c.Timeouts,
			QueueP95: millis(c.QueueP95MS), Stages: c.Stages}
	}
	return w
}

func millis(v int64) time.Duration { return time.Duration(v) * time.Millisecond }

func misses(cause Cause, w Window, t Targets) bool {
	switch cause {
	case CauseSlowMedian:
		return w.P50 > t.P50
	case CauseErratic:
		return w.Spread() > t.Spread
	case CauseTimeoutHeadroom:
		return w.TimeoutRuns > 0 || float64(w.P95) > t.TimeoutShare*float64(t.Timeout)
	}
	return false
}

func rounded(d time.Duration) string { return d.Round(time.Second).String() }

// trend reads "+20%" or "-5%" of the p50 and p95 against the previous window.
func trend(cur, prev time.Duration) string {
	if prev <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%+.0f%%", (float64(cur)/float64(prev)-1)*100)
}

// Markdown renders the report for the kaizen run's report and the card bodies.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## CI time (window %s, check timeout %s)\n\n", r.Window, r.Targets.Timeout)
	fmt.Fprintf(&b, "Targets: p50 under %s, p95/p50 under %.2f, p95 under %.0f%% of the timeout.\n\n",
		r.Targets.P50, r.Targets.Spread, r.Targets.TimeoutShare*100)
	b.WriteString("| subject | runs | p50 | p95 | max | p95/p50 | p50 trend | p95 trend | p95/timeout | infra | timeouts |\n|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, s := range r.Subjects {
		c := s.Current
		fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %.2f | %s | %s | %.0f%% | %.0f%% | %d |\n", s.Name, c.Runs, rounded(c.P50), rounded(c.P95), rounded(c.Max),
			c.Spread(), trend(c.P50, s.Previous.P50), trend(c.P95, s.Previous.P95), float64(c.P95)/float64(r.Targets.Timeout)*100, c.InfraShare*100, c.TimeoutRuns)
	}
	if len(r.Findings) == 0 {
		b.WriteString("\nAll targets met (a subject needs at least " + fmt.Sprint(MinRuns) + " runs in the window to be judged).\n")
	}
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "\nMissed: %s on %s.\n", f.Cause, strings.Join(f.Subjects, ", "))
	}
	return b.String()
}

// Draft is a card to file for one finding.
type Draft struct {
	Cause       Cause  `json:"cause"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Acceptance  string `json:"acceptance"`
}

var causeActions = map[Cause]string{
	CauseSlowMedian:      "Profile the slowest stages and tests below with their real timings, then cut the biggest: parallelise or shard the check, cache dependency installs, remove sleeps and network waits.",
	CauseErratic:         "Find what makes the slow runs slow (the stage with the widest p95 over p50, queue wait, a cold cache, a shared resource, a test that sleeps or waits on the network) and remove it; split a fast merge-gate tier from the slow checks.",
	CauseTimeoutHeadroom: "Bring p95 well under the timeout: profile the slowest stages, parallelise or shard, cache dependency installs, split a fast merge-gate tier from the slow checks, remove sleeps and network waits. Do not raise the timeout to make the numbers pass.",
}

// Drafts returns one card per finding, each with the numbers and the evidence.
func (r Report) Drafts() []Draft {
	var out []Draft
	for _, f := range r.Findings {
		var b strings.Builder
		fmt.Fprintf(&b, "Kaizen's CI-time signal missed the %s target for %s.\n\n%s\n", f.Cause, strings.Join(f.Subjects, ", "), r.Markdown())
		for _, name := range f.Subjects {
			for _, s := range r.Subjects {
				if s.Name == name {
					writeEvidence(&b, s)
				}
			}
		}
		fmt.Fprintf(&b, "\nWhat to do: %s\n\nNever weaken a check to hit a target: the same checks must keep passing.\n", causeActions[f.Cause])
		out = append(out, Draft{Cause: f.Cause,
			Title:       fmt.Sprintf("ci-time: %s on %s", f.Cause, strings.Join(f.Subjects, ", ")),
			Description: b.String(),
			Acceptance:  "In the next window the " + string(f.Cause) + " target is met for the listed subjects, with the same checks required and passing.",
		})
	}
	return out
}

func writeEvidence(b *strings.Builder, s Subject) {
	fmt.Fprintf(b, "\nEvidence for %s (queue wait p95 %s):\n", s.Name, rounded(s.Current.QueueP95))
	for _, st := range s.Current.Stages {
		fmt.Fprintf(b, "- stage %s: p50 %s p95 %s max %s (%d runs)\n", st.Stage, millis(st.P50MS).Round(time.Second), millis(st.P95MS).Round(time.Second), millis(st.MaxMS).Round(time.Second), st.Runs)
	}
	for _, t := range s.Current.SlowTests {
		fmt.Fprintf(b, "- test %s: mean %s max %s (%d runs)\n", t.Test, millis(t.MeanMS).Round(time.Millisecond), millis(t.MaxMS).Round(time.Millisecond), t.Runs)
	}
}
