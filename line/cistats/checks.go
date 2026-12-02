package cistats

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/report"
)

// CheckFilter narrows ComputeChecks; a zero field matches everything.
type CheckFilter struct {
	Since  time.Time
	Check  string
	Commit string
}

// CheckSummary is one required check's record over the filtered runs.
type CheckSummary struct {
	Check         string   `json:"check"`
	Runs          int      `json:"runs"`
	Passed        int      `json:"passed"`
	Failed        int      `json:"failed"`
	FailureRate   float64  `json:"failure_rate"` // failed / runs
	DurationP50MS int64    `json:"duration_p50_ms"`
	DurationP95MS int64    `json:"duration_p95_ms"`
	DurationMaxMS int64    `json:"duration_max_ms"`
	FlakyCommits  []string `json:"flaky_commits"` // commits where the check both passed and failed

	// The fields below come from the check executions (WithTimings); they
	// include executions that timed out or were cut short, which Runs and the
	// duration fields above leave out.
	Executions int            `json:"executions"`
	QueueP50MS int64          `json:"queue_p50_ms"` // waiting for the check slot
	QueueP95MS int64          `json:"queue_p95_ms"`
	QueueMaxMS int64          `json:"queue_max_ms"`
	RunP50MS   int64          `json:"run_p50_ms"` // holding the slot, running
	RunP95MS   int64          `json:"run_p95_ms"`
	RunMaxMS   int64          `json:"run_max_ms"`
	Timeouts   int            `json:"timeouts"`
	InfraCut   int            `json:"infra_cut"` // cancelled or engine-failed executions
	Stages     []StageSummary `json:"stages"`
}

// StageSummary is where a check's running time goes: one named stage over the
// executions that reported it.
type StageSummary struct {
	Stage string `json:"stage"`
	Runs  int    `json:"runs"`
	P50MS int64  `json:"p50_ms"`
	P95MS int64  `json:"p95_ms"`
	MaxMS int64  `json:"max_ms"`
}

// WithTimings adds the queue wait, run time, timeout and stage statistics of
// the check executions matching f to sums, which ComputeChecks produced for the
// same filter. A check whose only executions were cut short gets an entry too.
func WithTimings(sums []CheckSummary, runs []report.CheckRunRow, f CheckFilter) []CheckSummary {
	type agg struct {
		queue, run []int64
		timeouts   int
		infra      int
		stages     map[string][]int64
	}
	byCheck := map[string]*agg{}
	for _, r := range runs {
		if r.StartedAt.Before(f.Since) || f.Check != "" && r.Check != f.Check || f.Commit != "" && r.Commit != f.Commit {
			continue
		}
		a := byCheck[r.Check]
		if a == nil {
			a = &agg{stages: map[string][]int64{}}
			byCheck[r.Check] = a
		}
		a.queue = append(a.queue, r.StartedAt.Sub(r.QueuedAt).Milliseconds())
		a.run = append(a.run, r.FinishedAt.Sub(r.StartedAt).Milliseconds())
		switch r.Outcome {
		case report.CheckRunTimeout:
			a.timeouts++
		case report.CheckRunInfra:
			a.infra++
		}
		for _, st := range r.Stages {
			a.stages[st.Name] = append(a.stages[st.Name], st.DurationMS)
		}
	}
	index := map[string]int{}
	for i, s := range sums {
		index[s.Check] = i
	}
	for name, a := range byCheck {
		i, ok := index[name]
		if !ok {
			i = len(sums)
			sums = append(sums, CheckSummary{Check: name, FlakyCommits: []string{}})
		}
		s := &sums[i]
		s.Executions, s.Timeouts, s.InfraCut = len(a.run), a.timeouts, a.infra
		s.QueueP50MS, s.QueueP95MS, s.QueueMaxMS = percentile(a.queue, 0.5), percentile(a.queue, 0.95), maxOf(a.queue)
		s.RunP50MS, s.RunP95MS, s.RunMaxMS = percentile(a.run, 0.5), percentile(a.run, 0.95), maxOf(a.run)
		s.Stages = []StageSummary{}
		for stage, durations := range a.stages {
			s.Stages = append(s.Stages, StageSummary{Stage: stage, Runs: len(durations),
				P50MS: percentile(durations, 0.5), P95MS: percentile(durations, 0.95), MaxMS: maxOf(durations)})
		}
		sort.Slice(s.Stages, func(i, j int) bool {
			return s.Stages[i].P95MS > s.Stages[j].P95MS || s.Stages[i].P95MS == s.Stages[j].P95MS && s.Stages[i].Stage < s.Stages[j].Stage
		})
	}
	sort.Slice(sums, func(i, j int) bool { return sums[i].Check < sums[j].Check })
	return sums
}

func maxOf(values []int64) int64 {
	var m int64
	for _, v := range values {
		m = max(m, v)
	}
	return m
}

// RunningAge is how long a check has been running, for the running-age gauge.
type RunningAge struct {
	Check  string
	Holder string
	Age    time.Duration
}

// CheckPrometheus renders the check timing series in the text exposition
// format: windowed holds the quantile gauges' window, allTime the timeout
// counter, which must not shrink as the window moves.
func CheckPrometheus(windowed, allTime []CheckSummary, running []RunningAge) string {
	var b strings.Builder
	metric := func(name, kind, help string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	}
	metric("sweatshop_check_duration_seconds", "gauge", "Time a check held the slot running, quantiles over the last 7 days; timed-out and cut-short runs included.")
	for _, s := range windowed {
		fmt.Fprintf(&b, "sweatshop_check_duration_seconds{check=%q,quantile=\"0.5\"} %g\n", s.Check, float64(s.RunP50MS)/1000)
		fmt.Fprintf(&b, "sweatshop_check_duration_seconds{check=%q,quantile=\"0.95\"} %g\n", s.Check, float64(s.RunP95MS)/1000)
	}
	metric("sweatshop_check_queue_seconds", "gauge", "Time a check's request waited for the check slot, quantiles over the last 7 days.")
	for _, s := range windowed {
		fmt.Fprintf(&b, "sweatshop_check_queue_seconds{check=%q,quantile=\"0.5\"} %g\n", s.Check, float64(s.QueueP50MS)/1000)
		fmt.Fprintf(&b, "sweatshop_check_queue_seconds{check=%q,quantile=\"0.95\"} %g\n", s.Check, float64(s.QueueP95MS)/1000)
	}
	metric("sweatshop_check_timeouts_total", "counter", "Check runs that hit the check timeout.")
	for _, s := range allTime {
		fmt.Fprintf(&b, "sweatshop_check_timeouts_total{check=%q} %d\n", s.Check, s.Timeouts)
	}
	metric("sweatshop_check_running_age_seconds", "gauge", "How long each check running now has been running; no series when none is.")
	for _, r := range running {
		fmt.Fprintf(&b, "sweatshop_check_running_age_seconds{check=%q,holder=%q} %g\n", r.Check, r.Holder, r.Age.Seconds())
	}
	return b.String()
}

// ComputeChecks summarises the check results matching f, one entry per check
// name, sorted by name.
func ComputeChecks(rows []report.CheckRow, f CheckFilter) []CheckSummary {
	type agg struct {
		durations      []int64
		passed, failed int
		outcomes       map[string][2]bool // commit -> seen [pass, fail]
	}
	byCheck := map[string]*agg{}
	for _, r := range rows {
		if r.StartedAt.Before(f.Since) || f.Check != "" && r.Check != f.Check || f.Commit != "" && r.Commit != f.Commit {
			continue
		}
		a := byCheck[r.Check]
		if a == nil {
			a = &agg{outcomes: map[string][2]bool{}}
			byCheck[r.Check] = a
		}
		a.durations = append(a.durations, r.DurationMS)
		seen := a.outcomes[r.Commit]
		if r.ExitCode == 0 {
			a.passed++
			seen[0] = true
		} else {
			a.failed++
			seen[1] = true
		}
		a.outcomes[r.Commit] = seen
	}
	out := []CheckSummary{}
	for name, a := range byCheck {
		runs := a.passed + a.failed
		s := CheckSummary{Check: name, Runs: runs, Passed: a.passed, Failed: a.failed,
			FailureRate:   float64(a.failed) / float64(runs),
			DurationP50MS: percentile(a.durations, 0.5), DurationP95MS: percentile(a.durations, 0.95),
			FlakyCommits: []string{}}
		for _, d := range a.durations {
			s.DurationMaxMS = max(s.DurationMaxMS, d)
		}
		for commit, seen := range a.outcomes {
			if seen[0] && seen[1] {
				s.FlakyCommits = append(s.FlakyCommits, commit)
			}
		}
		sort.Strings(s.FlakyCommits)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Check < out[j].Check })
	return out
}

// CheckText renders check summaries for `sweatshop line ci stats`.
func CheckText(sums []CheckSummary) string {
	if len(sums) == 0 {
		return "no check runs\n"
	}
	var b strings.Builder
	for _, s := range sums {
		fmt.Fprintf(&b, "%s: runs %d passed %d failed %d (%.1f%% failing) duration p50 %s p95 %s max %s\n",
			s.Check, s.Runs, s.Passed, s.Failed, s.FailureRate*100, ms(s.DurationP50MS), ms(s.DurationP95MS), ms(s.DurationMaxMS))
		if s.Executions > 0 {
			fmt.Fprintf(&b, "  %d executions: queue wait p50 %s p95 %s max %s; run time p50 %s p95 %s max %s; timeouts %d, cut short %d\n",
				s.Executions, ms(s.QueueP50MS), ms(s.QueueP95MS), ms(s.QueueMaxMS), ms(s.RunP50MS), ms(s.RunP95MS), ms(s.RunMaxMS), s.Timeouts, s.InfraCut)
		}
		for _, st := range s.Stages {
			fmt.Fprintf(&b, "  stage %s: p50 %s p95 %s max %s (%d runs)\n", st.Stage, ms(st.P50MS), ms(st.P95MS), ms(st.MaxMS), st.Runs)
		}
		if len(s.FlakyCommits) > 0 {
			fmt.Fprintf(&b, "  flaky on commits: %s\n", strings.Join(s.FlakyCommits, " "))
		}
	}
	return b.String()
}
