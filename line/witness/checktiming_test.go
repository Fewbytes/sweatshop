package witness

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/report"
)

type reportCheckRuns []report.CheckRunRow

func (m *reportCheckRuns) RecordCheckRuns(_ context.Context, rows []report.CheckRunRow) error {
	*m = append(*m, rows...)
	return nil
}

// fakeClock is the witness's clock, moved only by the test or its runner.
type fakeClock struct{ at time.Time }

func (c *fakeClock) now() time.Time { return c.at }

// timedRunner takes took on the clock, after writing stageFile (when set) to
// the checkout's stage-timings path, as a check command would.
type timedRunner struct {
	clock     *fakeClock
	took      time.Duration
	stageFile func(path string) error
	seen      []RunningCheck
	running   *RunningChecks
}

func (r *timedRunner) Run(_ context.Context, dir, _ string) (RunResult, error) {
	r.seen = r.running.Snapshot()
	if r.stageFile != nil {
		if err := r.stageFile(filepath.Join(dir, report.StageTimingsFile)); err != nil {
			return RunResult{}, err
		}
	}
	r.clock.at = r.clock.at.Add(r.took)
	return RunResult{EvidenceID: "ev_x"}, nil
}

var checkTimingStart = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

// attestTimed runs one attestation of a one-check constitution whose runner
// takes 2 minutes, for a request that began waiting 5 minutes earlier.
func attestTimed(t *testing.T, stageFile func(path string) error) (reportCheckRuns, *timedRunner) {
	t.Helper()
	s := newSource(t)
	w, _ := newWitness(t)
	clock := &fakeClock{at: checkTimingStart}
	runner := &timedRunner{clock: clock, took: 2 * time.Minute, stageFile: stageFile, running: &RunningChecks{}}
	rows := reportCheckRuns{}
	w.Now, w.Runner, w.Running = clock.now, runner, runner.running
	w.Reporter = &report.Reporter{CheckRuns: &rows}
	ctx := WithRequest(s.ctx, Request{Holder: report.HolderMerge, QueuedAt: checkTimingStart.Add(-5 * time.Minute)})
	if _, err := w.Attest(ctx, s.repo.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	return rows, runner
}

func TestAttestRecordsQueueWaitRunTimeHolderAndReportedStages(t *testing.T) {
	rows, _ := attestTimed(t, func(path string) error {
		return os.WriteFile(path, []byte(`[{"name":"lint","seconds":30},{"name":"test","seconds":90.5}]`), 0o644)
	})
	if len(rows) != 1 {
		t.Fatalf("check runs = %+v, want one", rows)
	}
	got := rows[0]
	want := report.CheckRunRow{
		RunID: got.RunID, Commit: got.Commit, Role: "maker", Holder: report.HolderMerge, Check: "check",
		QueuedAt: checkTimingStart.Add(-5 * time.Minute), StartedAt: checkTimingStart, FinishedAt: checkTimingStart.Add(2 * time.Minute),
		Outcome: report.CheckRunPassed,
		Stages:  []report.Stage{{Name: "lint", DurationMS: 30000}, {Name: "test", DurationMS: 90500}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("check run = %+v, want %+v", got, want)
	}
}

func TestCheckWithoutStageTimingsIsOneStageForTheWholeCommand(t *testing.T) {
	rows, _ := attestTimed(t, nil)
	if want := []report.Stage{{Name: "check", DurationMS: 120000}}; !reflect.DeepEqual(rows[0].Stages, want) {
		t.Fatalf("stages = %+v, want %+v", rows[0].Stages, want)
	}
}

func TestStageTimingsThatAreMalformedOrASymlinkFallBackToTheWholeCommand(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`[{"name":"stolen","seconds":1}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func(string) error{
		"malformed": func(path string) error { return os.WriteFile(path, []byte(`not json`), 0o644) },
		"negative":  func(path string) error { return os.WriteFile(path, []byte(`[{"name":"x","seconds":-1}]`), 0o644) },
		"symlink":   func(path string) error { return os.Symlink(secret, path) },
	} {
		t.Run(name, func(t *testing.T) {
			rows, _ := attestTimed(t, write)
			if want := []report.Stage{{Name: "check", DurationMS: 120000}}; !reflect.DeepEqual(rows[0].Stages, want) {
				t.Fatalf("stages = %+v, want the whole-command stage %+v", rows[0].Stages, want)
			}
		})
	}
}

func TestRunningCheckIsTrackedWhileItRunsAndGoneAfter(t *testing.T) {
	rows, runner := attestTimed(t, nil)
	if len(runner.seen) != 1 || runner.seen[0].Check != "check" || runner.seen[0].Holder != report.HolderMerge || runner.seen[0].StartedAt != checkTimingStart {
		t.Fatalf("running during the check = %+v", runner.seen)
	}
	if runner.seen[0].WarnAfter != 18*time.Minute {
		t.Fatalf("warn after = %s, want 60%% of the default 30m timeout", runner.seen[0].WarnAfter)
	}
	if left := runner.running.Snapshot(); len(left) != 0 || len(rows) != 1 {
		t.Fatalf("still running after the attestation: %+v", left)
	}
}

func TestTakeOverdueReportsEachRunningCheckOnce(t *testing.T) {
	var tracker RunningChecks
	end := tracker.Begin(RunningCheck{Check: "ci", StartedAt: checkTimingStart, WarnAfter: 27 * time.Minute, Timeout: 45 * time.Minute})
	if got := tracker.TakeOverdue(checkTimingStart.Add(26 * time.Minute)); len(got) != 0 {
		t.Fatalf("warned before warn_after: %+v", got)
	}
	if got := tracker.TakeOverdue(checkTimingStart.Add(28 * time.Minute)); len(got) != 1 || got[0].Check != "ci" {
		t.Fatalf("overdue = %+v, want ci", got)
	}
	if got := tracker.TakeOverdue(checkTimingStart.Add(40 * time.Minute)); len(got) != 0 {
		t.Fatalf("warned twice: %+v", got)
	}
	end()
	if got := tracker.Snapshot(); len(got) != 0 {
		t.Fatalf("running after end: %+v", got)
	}
}

func TestAttestTimeoutIsRecordedAsATimedOutCheckRun(t *testing.T) {
	s := newSource(t)
	w, _ := newWitness(t)
	w.Constitution.Checks.Timeout = "100ms"
	w.Runner = blockingRunner{}
	rows := reportCheckRuns{}
	w.Reporter = &report.Reporter{CheckRuns: &rows}
	if _, err := w.Attest(WithRequest(s.ctx, Request{Holder: report.HolderViceroyBootstrap, QueuedAt: time.Now()}), s.repo.Dir, "HEAD"); err == nil {
		t.Fatal("want a timeout error")
	}
	if len(rows) != 1 || rows[0].Outcome != report.CheckRunTimeout || rows[0].Holder != report.HolderViceroyBootstrap || rows[0].Check != "check" {
		t.Fatalf("check runs = %+v, want one timed-out check by the viceroy bootstrap", rows)
	}
}

func TestAttestWithoutARequestIsRecordedAsUnattributed(t *testing.T) {
	s := newSource(t)
	w, _ := newWitness(t)
	rows := reportCheckRuns{}
	w.Reporter = &report.Reporter{CheckRuns: &rows}
	if _, err := w.Attest(s.ctx, s.repo.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Holder != report.HolderUnattributed {
		t.Fatalf("check runs = %+v, want holder %q", rows, report.HolderUnattributed)
	}
}

// blockedInner ignores cancellation until the test releases it, like an engine
// client that takes its time to exit after being signalled.
type blockedInner struct{ started, release chan struct{} }

func (b blockedInner) Run(ctx context.Context, _, _ string) (RunResult, error) {
	close(b.started)
	<-b.release
	return RunResult{}, ctx.Err()
}

func TestContainerRunnerStopsContainerAsSoonAsRequestIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inner := blockedInner{started: make(chan struct{}), release: make(chan struct{})}
	removed := make(chan string, 2)
	cr := ContainerRunner{Inner: inner, Line: testLine, Engine: "docker", Image: "ci:1", Remove: func(name string) { removed <- name }}
	done := make(chan error, 1)
	go func() { _, err := cr.Run(ctx, "/x", "just ci"); done <- err }()
	<-inner.started
	cancel()
	if name := <-removed; name == "" {
		t.Fatal("cancelled request removed no container")
	}
	close(inner.release)
	if err := <-done; err == nil {
		t.Fatal("cancelled run reported success")
	}
}
