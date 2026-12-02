package report

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Holder says which line request held the check slot for a check run.
type Holder string

const (
	HolderMerge            Holder = "merge"
	HolderAttest           Holder = "attest"
	HolderViceroyBootstrap Holder = "viceroy_bootstrap"
	// HolderUnattributed is a run whose caller did not say who it was: a witness
	// used outside the station API.
	HolderUnattributed Holder = "unattributed"
)

// Stage is one named part of a check's running time.
type Stage struct {
	Name       string `json:"name"`
	DurationMS int64  `json:"duration_ms"`
}

// StageTimingsFile is the file, in the check's working directory, where a check
// command may write its stage timings (path in $SWEATSHOP_STAGE_TIMINGS): a
// JSON array of {"name": "lint", "seconds": 12.5}.
const StageTimingsFile = ".sweatshop-stage-timings.json"

const (
	// MaxStageTimingsBytes bounds a stage-timings file.
	MaxStageTimingsBytes = 64 << 10
	maxStages            = 64
)

// ParseStageTimings reads the contents of a StageTimingsFile. The file is
// written by agent-authored check code, so it is bounded and every stage must
// have a name and a finite, non-negative duration.
func ParseStageTimings(data []byte) ([]Stage, error) {
	if len(data) > MaxStageTimingsBytes {
		return nil, fmt.Errorf("stage timings are %d bytes; the limit is %d", len(data), MaxStageTimingsBytes)
	}
	var in []struct {
		Name    string  `json:"name"`
		Seconds float64 `json:"seconds"`
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf(`stage timings: want [{"name": "lint", "seconds": 12.5}]: %w`, err)
	}
	if len(in) > maxStages {
		return nil, fmt.Errorf("stage timings list %d stages; the limit is %d", len(in), maxStages)
	}
	stages := make([]Stage, 0, len(in))
	for i, s := range in {
		if s.Name == "" || len(s.Name) > 128 {
			return nil, fmt.Errorf("stage timings[%d]: want a name of 1 to 128 bytes", i)
		}
		if math.IsNaN(s.Seconds) || math.IsInf(s.Seconds, 0) || s.Seconds < 0 {
			return nil, fmt.Errorf("stage timings[%d] %q: seconds must be finite and not negative", i, s.Name)
		}
		stages = append(stages, Stage{Name: s.Name, DurationMS: int64(s.Seconds * 1000)})
	}
	return stages, nil
}

// CutCheck is the check that an infra run was running when it was cut short.
type CutCheck struct {
	Name       string
	StartedAt  time.Time
	FinishedAt time.Time
	TimedOut   bool // the check timeout fired, as opposed to a cancel or engine error
}

// CheckRunOutcome is how one check run ended. Unlike CheckRow, it exists for
// runs that could not judge the commit too.
type CheckRunOutcome string

const (
	CheckRunPassed  CheckRunOutcome = "passed"
	CheckRunFailed  CheckRunOutcome = "failed"
	CheckRunTimeout CheckRunOutcome = "timeout"
	CheckRunInfra   CheckRunOutcome = "infra"
)

// CheckRunRow is one execution of one check: when its request began waiting for
// the check slot, when the check started and finished, and where the time went.
// The queue wait is StartedAt - QueuedAt, the run time FinishedAt - StartedAt.
type CheckRunRow struct {
	RunID      string          `json:"run_id"`
	Commit     string          `json:"commit"`
	Role       string          `json:"role"`
	Holder     Holder          `json:"holder"`
	Check      string          `json:"check"`
	QueuedAt   time.Time       `json:"queued_at"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at"`
	Outcome    CheckRunOutcome `json:"outcome"`
	Stages     []Stage         `json:"stages"`
}

// CheckRunStore saves check executions to the master database.
type CheckRunStore interface {
	RecordCheckRuns(ctx context.Context, rows []CheckRunRow) error
}

// checkRunRows lists every check the run executed, including the one an infra
// run was cut in. The first check waited since the run's QueuedAt; later checks
// started the moment the previous one finished, so they waited for nothing.
func checkRunRows(r Run) []CheckRunRow {
	var rows []CheckRunRow
	queued := r.QueuedAt
	add := func(name string, started, finished time.Time, outcome CheckRunOutcome, stages []Stage) {
		rows = append(rows, CheckRunRow{
			RunID: r.ID(), Commit: r.Commit, Role: r.Role, Holder: r.Holder, Check: name,
			QueuedAt: queued.UTC(), StartedAt: started.UTC(), FinishedAt: finished.UTC(), Outcome: outcome, Stages: stages,
		})
		queued = finished
	}
	for _, c := range r.Checks {
		outcome := CheckRunPassed
		if c.ExitCode != 0 {
			outcome = CheckRunFailed
		}
		add(c.Name, c.StartedAt, c.FinishedAt, outcome, c.Stages)
	}
	if r.Cut != nil {
		outcome := CheckRunInfra
		if r.Cut.TimedOut {
			outcome = CheckRunTimeout
		}
		add(r.Cut.Name, r.Cut.StartedAt, r.Cut.FinishedAt, outcome, nil)
	}
	return rows
}
