package heijunka

import (
	"context"
	"errors"
	"github.com/Fewbytes/sweatshop/line/cistats"
	"github.com/Fewbytes/sweatshop/line/linestore"
	"github.com/Fewbytes/sweatshop/line/station"
	"strings"
	"testing"
	"time"
)

func TestDecide(t *testing.T) {
	p := DefaultPolicy
	tests := []struct {
		name string
		s    Snapshot
		want Levels
	}{
		{"no pending cards falls toward the minimum", Snapshot{Current: Levels{3, 3}}, Levels{2, 2}},
		{"idle at the minimum stays", Snapshot{Current: Levels{1, 1}}, Levels{1, 1}},
		{"large backlog grows one step", Snapshot{Ready: 20, Current: Levels{1, 1}}, Levels{2, 2}},
		{"large backlog stops at the cap", Snapshot{Ready: 20, Current: Levels{4, 4}}, Levels{4, 4}},
		{"in-progress cards count as backlog", Snapshot{InProgress: 6, Current: Levels{1, 1}}, Levels{2, 2}},
		{"first wake from nothing reaches the minimum", Snapshot{}, Levels{1, 1}},
		{"stopped line holds agents and limits WIP to the fix", Snapshot{Ready: 20, Stopped: true, Current: Levels{3, 3}}, Levels{3, 1}},
	}
	for _, tt := range tests {
		if got := Decide(tt.s, p); got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestPolicyValidate(t *testing.T) {
	if err := DefaultPolicy.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := DefaultPolicy
	bad.CardsPerAgent = 0
	if bad.Validate() == nil {
		t.Fatal("zero CardsPerAgent accepted")
	}
}

type fakeObserver struct {
	snap Snapshot
	err  error
}

func (f *fakeObserver) Observe(context.Context) (Snapshot, error) { return f.snap, f.err }

type fakeActuator struct {
	applied []Levels
	err     error
}

func (f *fakeActuator) Apply(_ context.Context, l Levels) error {
	f.applied = append(f.applied, l)
	return f.err
}

func TestStepAppliesOnlyChanges(t *testing.T) {
	obs := &fakeObserver{snap: Snapshot{Ready: 20, Current: Levels{1, 1}}}
	act := &fakeActuator{}
	w := &Worker{Observer: obs, Actuator: act, Policy: DefaultPolicy}
	if _, err := w.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	obs.snap.Current = Levels{4, 4}
	if _, err := w.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(act.applied) != 1 || act.applied[0] != (Levels{2, 2}) {
		t.Fatalf("applied %+v, want only {2 2}", act.applied)
	}
}

func TestStepErrors(t *testing.T) {
	boom := errors.New("boom")
	w := &Worker{Observer: &fakeObserver{err: boom}, Actuator: &fakeActuator{}, Policy: DefaultPolicy}
	if _, err := w.Step(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("observe error not returned: %v", err)
	}
	w = &Worker{Observer: &fakeObserver{snap: Snapshot{Ready: 9}}, Actuator: &fakeActuator{err: boom}, Policy: DefaultPolicy}
	if _, err := w.Step(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("apply error not returned: %v", err)
	}
}

func TestRunWakesOnPoke(t *testing.T) {
	obs := &fakeObserver{snap: Snapshot{Ready: 20, Current: Levels{1, 1}}}
	act := &fakeActuator{}
	poke := make(chan struct{})
	w := &Worker{Observer: obs, Actuator: act, Policy: DefaultPolicy, Interval: time.Hour, Poke: poke}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- w.Run(ctx) }()
	poke <- struct{}{} // first Step ran before the select accepted this
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(act.applied) != 2 {
		t.Fatalf("want a start step and a poked step, got %d applies", len(act.applied))
	}
}

type fakeLevelsAPI struct{ published []linestore.Levels }

func (f *fakeLevelsAPI) PublishHeijunkaLevels(_ context.Context, l linestore.Levels) error {
	f.published = append(f.published, l)
	return nil
}

func TestStepPublishesBalancedLevelsFromBacklog(t *testing.T) {
	levels := &fakeLevelsAPI{}
	obs := &fakeObserver{snap: Snapshot{Ready: 5, InProgress: 1, Current: Levels{1, 1}}}
	w := &Worker{Observer: obs, Actuator: LevelsPublisher{API: levels}, Policy: DefaultPolicy}
	got, err := w.Step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := Levels{Agents: 2, WIPLimit: 2} // backlog 6 wants 3 agents; one step per wake
	if got != want {
		t.Fatalf("Step returned %+v, want %+v", got, want)
	}
	if len(levels.published) != 1 || Levels(levels.published[0]) != want {
		t.Fatalf("published %+v; want [%+v]", levels.published, want)
	}
}

// idleLine is a line with spare capacity: no backlog, one idle maker, an idle
// kaizen station that has not run for a day.
func idleLine() Snapshot {
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	return Snapshot{MakersAlive: 1, Now: now, Master: "m2", KaizenIdle: true, KaizenLastRun: now.Add(-24 * time.Hour)}
}

func TestShouldRequestKaizen(t *testing.T) {
	p := DefaultPolicy
	for _, tc := range []struct {
		name   string
		mutate func(*Snapshot)
		want   bool
	}{
		{"spare capacity", func(*Snapshot) {}, true},
		{"kaizen never ran", func(s *Snapshot) { s.KaizenLastRun = time.Time{} }, true},
		{"previous request answered on an older master", func(s *Snapshot) {
			s.KaizenRequest = &station.KaizenRequest{State: station.KaizenRequestDeclined, Master: "m1"}
		}, true},
		{"cord pulled", func(s *Snapshot) { s.Stopped = true }, false},
		{"cards ready", func(s *Snapshot) { s.Ready = 1 }, false},
		{"every maker busy", func(s *Snapshot) { s.InProgress = 1 }, false},
		{"no maker alive", func(s *Snapshot) { s.MakersAlive = 0 }, false},
		{"kaizen busy or silent", func(s *Snapshot) { s.KaizenIdle = false }, false},
		{"kaizen ran inside the gap", func(s *Snapshot) { s.KaizenLastRun = s.Now.Add(-time.Hour) }, false},
		{"request pending", func(s *Snapshot) {
			s.KaizenRequest = &station.KaizenRequest{State: station.KaizenRequestPending, Master: "m1"}
		}, false},
		{"declined on this master", func(s *Snapshot) {
			s.KaizenRequest = &station.KaizenRequest{State: station.KaizenRequestDeclined, Master: "m2", Reason: "master has not moved since the last run"}
		}, false},
	} {
		s := idleLine()
		tc.mutate(&s)
		if got := ShouldRequestKaizen(s, p); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
		}
	}
}

type fakeKaizen struct{ requests int }

func (f *fakeKaizen) RequestKaizen(context.Context) error { f.requests++; return nil }

func TestStepRequestsKaizenOnlyWhenTheLineHasCapacity(t *testing.T) {
	obs := &fakeObserver{snap: idleLine()}
	kz := &fakeKaizen{}
	w := &Worker{Observer: obs, Actuator: &fakeActuator{}, Policy: DefaultPolicy, Kaizen: kz}
	if _, err := w.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	obs.snap.Ready = 3
	if _, err := w.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if kz.requests != 1 {
		t.Fatalf("got %d requests, want 1", kz.requests)
	}
}

func TestThrottle(t *testing.T) {
	p := DefaultPolicy
	min20 := 20 * time.Minute
	tests := []struct {
		name       string
		s          Snapshot
		want       Levels
		wantLevels Levels
		reason     string
	}{
		{"no check timings leaves levels alone",
			Snapshot{Current: Levels{4, 4}}, Levels{4, 4}, Levels{4, 4}, ""},
		{"short queue leaves levels alone",
			Snapshot{Current: Levels{3, 3}, Check: CheckLoad{QueueWait: 5 * time.Minute, RunTime: min20, BaselineRun: min20}}, Levels{3, 3}, Levels{3, 3}, ""},
		{"queue wait of two run times halves the agents",
			Snapshot{Current: Levels{4, 4}, Check: CheckLoad{QueueWait: 2 * min20, RunTime: min20, BaselineRun: min20}}, Levels{4, 4}, Levels{2, 2}, "agents capped at 2"},
		{"a long queue never takes the line below one agent",
			Snapshot{Current: Levels{2, 2}, Check: CheckLoad{QueueWait: 50 * min20, RunTime: min20, BaselineRun: min20}}, Levels{2, 2}, Levels{1, 1}, "agents capped at 1"},
		{"a cap never raises what Decide chose",
			Snapshot{Current: Levels{4, 4}, Check: CheckLoad{QueueWait: 2 * min20, RunTime: min20, BaselineRun: min20}}, Levels{1, 1}, Levels{1, 1}, ""},
		{"inflated run time with several cards in progress holds WIP and agents",
			Snapshot{Current: Levels{2, 2}, InProgress: 2, Check: CheckLoad{RunTime: 40 * time.Minute, BaselineRun: min20}}, Levels{3, 3}, Levels{2, 2}, "no new cards offered"},
		{"inflated run time with one card in progress changes nothing",
			Snapshot{Current: Levels{2, 2}, InProgress: 1, Check: CheckLoad{RunTime: 40 * time.Minute, BaselineRun: min20}}, Levels{3, 3}, Levels{3, 3}, ""},
		{"a stopped line is not throttled",
			Snapshot{Stopped: true, Current: Levels{4, 1}, Check: CheckLoad{QueueWait: 2 * min20, RunTime: min20}}, Levels{4, 1}, Levels{4, 1}, ""},
	}
	for _, tt := range tests {
		got, reasons := Throttle(tt.s, p, tt.want)
		if got != tt.wantLevels {
			t.Errorf("%s: got %+v, want %+v (reasons %q)", tt.name, got, tt.wantLevels, reasons)
		}
		if tt.reason == "" && len(reasons) > 0 || tt.reason != "" && !strings.Contains(strings.Join(reasons, "\n"), tt.reason) {
			t.Errorf("%s: reasons %q, want one containing %q", tt.name, reasons, tt.reason)
		}
	}
}

type fakeCheckStats struct {
	bySince map[string][]cistats.CheckSummary
}

func (f fakeCheckStats) CheckStats(_ context.Context, since, _, _ string) ([]cistats.CheckSummary, error) {
	return f.bySince[since], nil
}

func TestReadCheckLoadSeparatesRecentFromBaseline(t *testing.T) {
	api := fakeCheckStats{bySince: map[string][]cistats.CheckSummary{
		"6h": {{Check: "ci", Executions: 5, QueueP50MS: 600_000, RunP50MS: 1_800_000}, {Check: "lint", Executions: 1, RunP50MS: 1000}},
		"7d": {{Check: "ci", Executions: 50, RunP50MS: 1_200_000}},
	}}
	got, err := ReadCheckLoad(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	want := CheckLoad{QueueWait: 10 * time.Minute, RunTime: 30 * time.Minute, BaselineRun: 20 * time.Minute}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
