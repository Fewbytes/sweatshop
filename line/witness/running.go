package witness

import (
	"context"
	"sync"
	"time"

	"github.com/Fewbytes/sweatshop/line/report"
)

// Request says what asked for a check run and when it began waiting for the
// check slot, so a run's queue wait can be told from its run time.
type Request struct {
	Holder   report.Holder
	QueuedAt time.Time
}

type requestKey struct{}

// WithRequest returns ctx carrying req for the witness run it is passed to. A
// context carries it because the run is started through several layers (merge,
// attest, viceroy succession) that have no use for it.
func WithRequest(ctx context.Context, req Request) context.Context {
	return context.WithValue(ctx, requestKey{}, req)
}

// RunningCheck is a check that is executing now.
type RunningCheck struct {
	Check     string
	Commit    string
	Holder    report.Holder
	StartedAt time.Time
	Timeout   time.Duration
	// WarnAfter is the running time after which TakeOverdue reports the check.
	WarnAfter time.Duration
}

// Age is how long the check has been running at now.
func (c RunningCheck) Age(now time.Time) time.Duration { return now.Sub(c.StartedAt) }

// RunningChecks tracks the checks executing now, for the running-age metric
// and the warning before a timeout. The zero value is ready; a nil
// *RunningChecks tracks nothing.
type RunningChecks struct {
	mu      sync.Mutex
	next    int
	running map[int]*trackedCheck
}

type trackedCheck struct {
	RunningCheck
	warned bool
}

// Begin registers c as running and returns the function that unregisters it.
func (t *RunningChecks) Begin(c RunningCheck) (end func()) {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running == nil {
		t.running = map[int]*trackedCheck{}
	}
	id := t.next
	t.next++
	t.running[id] = &trackedCheck{RunningCheck: c}
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.running, id)
	}
}

// Snapshot lists the checks running now, in no particular order.
func (t *RunningChecks) Snapshot() []RunningCheck {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RunningCheck, 0, len(t.running))
	for _, c := range t.running {
		out = append(out, c.RunningCheck)
	}
	return out
}

// TakeOverdue returns the checks that have run past their WarnAfter at now and
// were not returned before, so each check is warned about once.
func (t *RunningChecks) TakeOverdue(now time.Time) []RunningCheck {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []RunningCheck
	for _, c := range t.running {
		if !c.warned && c.Age(now) > c.WarnAfter {
			c.warned = true
			out = append(out, c.RunningCheck)
		}
	}
	return out
}
