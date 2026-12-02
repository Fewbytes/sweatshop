package citime

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/report"
)

var now = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

var targets = Targets{P50: 10 * time.Minute, Spread: 1.5, TimeoutShare: 0.5, Timeout: 45 * time.Minute}

// lineRuns makes one passed run per duration, one hour apart, the last ending
// daysAgo days before now.
func lineRuns(daysAgo int, durations ...time.Duration) []report.Stats {
	var runs []report.Stats
	for i, d := range durations {
		runs = append(runs, report.Stats{RunID: "r", Passed: true, DurationMS: d.Milliseconds(),
			StartedAt: now.AddDate(0, 0, -daysAgo).Add(-time.Duration(i) * time.Hour)})
	}
	return runs
}

func causes(r Report) []Cause {
	var out []Cause
	for _, f := range r.Findings {
		out = append(out, f.Cause)
	}
	return out
}

func assess(runs []report.Stats, checkRuns []report.CheckRunRow) Report {
	return Assess(Input{Now: now, Window: 7 * 24 * time.Hour, Targets: targets, Runs: runs, CheckRuns: checkRuns})
}

func TestSlowErraticRunsMissEveryTargetAndShowTheTrend(t *testing.T) {
	m := time.Minute
	runs := append(lineRuns(1, 20*m, 20*m, 20*m, 20*m, 32*m, 32*m), lineRuns(9, 10*m, 10*m, 10*m, 10*m, 10*m, 10*m)...)
	r := assess(runs, nil)
	if want := []Cause{CauseSlowMedian, CauseErratic, CauseTimeoutHeadroom}; !slices.Equal(causes(r), want) {
		t.Fatalf("causes = %v, want %v", causes(r), want)
	}
	md := r.Markdown()
	for _, want := range []string{"| line | 6 | 20m0s | 32m0s | 32m0s | 1.60 | +100% | +220% | 71% |", "Missed: slow-median on line."} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
}

func TestSteadyFastRunsMissNothing(t *testing.T) {
	m := time.Minute
	if r := assess(lineRuns(1, 8*m, 8*m, 9*m, 9*m, 9*m), nil); len(r.Findings) != 0 {
		t.Fatalf("findings = %+v", r.Findings)
	}
}

func TestTooFewRunsAreNotJudged(t *testing.T) {
	if r := assess(lineRuns(1, 40*time.Minute), nil); len(r.Findings) != 0 {
		t.Fatalf("findings from one run: %+v", r.Findings)
	}
}

func TestACheckThatTimedOutMissesTimeoutHeadroomWithItsStagesAsEvidence(t *testing.T) {
	var runs []report.CheckRunRow
	for i := range MinRuns {
		start := now.Add(-time.Duration(i+1) * time.Hour)
		runs = append(runs, report.CheckRunRow{Check: "ci", QueuedAt: start, StartedAt: start, FinishedAt: start.Add(5 * time.Minute),
			Outcome: report.CheckRunPassed, Stages: []report.Stage{{Name: "test", DurationMS: 240000}}})
	}
	runs[0].FinishedAt = runs[0].StartedAt.Add(45 * time.Minute)
	runs[0].Outcome = report.CheckRunTimeout
	r := assess(nil, runs)
	if want := []Cause{CauseErratic, CauseTimeoutHeadroom}; !slices.Equal(causes(r), want) || r.Findings[1].Subjects[0] != "ci" {
		t.Fatalf("findings = %+v", r.Findings)
	}
	d := r.Drafts()
	if len(d) != 2 || !strings.Contains(d[1].Description, "- stage test: p50 4m0s") || !strings.Contains(d[1].Description, "Never weaken a check") {
		t.Fatalf("drafts = %+v", d)
	}
}
