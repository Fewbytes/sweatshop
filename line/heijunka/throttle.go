package heijunka

import (
	"context"
	"fmt"
	"time"

	"github.com/Fewbytes/sweatshop/line/cistats"
)

// CheckLoad is what the line's check slot looks like now. Merges and attests
// go through one slot, so the line's throughput is bounded by 1 / run time and
// agents beyond that only lengthen the queue.
type CheckLoad struct {
	QueueWait   time.Duration // recent median wait for the slot
	RunTime     time.Duration // recent median time holding the slot
	BaselineRun time.Duration // the line's own median run time over a longer window
}

// checkLoadRecent and checkLoadBaseline are the windows CheckLoad is read over.
const (
	checkLoadRecent   = "6h"
	checkLoadBaseline = "7d"
)

// Throttle lowers want, which Decide produced, so the check slot is not
// overrun. It is pure and returns one reason for each cap it applied, for the
// kaizen report. It never raises a level, so WIP stays at or under the backlog
// level, and it never goes below one agent and one card.
//
//   - Little's law: queue length is arrival rate times wait, and arrivals scale
//     with agents. When the measured wait for the slot exceeds
//     QueueWaitTarget x run time, agents are scaled down by target / measured.
//   - When recent run time exceeds RunInflation x the baseline while more than
//     one maker is working, no new card is offered (WIP is held at the cards in
//     progress) and agents do not grow. Runs are never killed.
func Throttle(s Snapshot, p Policy, want Levels) (Levels, []string) {
	if s.Stopped || s.Check.RunTime <= 0 {
		return want, nil
	}
	var reasons []string
	limit := want
	if allowed := time.Duration(p.QueueWaitTarget * float64(s.Check.RunTime)); s.Check.QueueWait > allowed {
		agents := max(1, int(float64(s.Current.Agents)*float64(allowed)/float64(s.Check.QueueWait)))
		if agents < limit.Agents {
			limit.Agents = agents
			reasons = append(reasons, fmt.Sprintf("check queue wait %s exceeds %.1f x run time %s: agents capped at %d",
				s.Check.QueueWait.Round(time.Second), p.QueueWaitTarget, s.Check.RunTime.Round(time.Second), agents))
		}
	}
	limit.WIPLimit = min(limit.WIPLimit, limit.Agents*p.WIPPerAgent)
	if s.Check.BaselineRun > 0 && float64(s.Check.RunTime) > p.RunInflation*float64(s.Check.BaselineRun) && s.InProgress > 1 {
		limit.Agents = min(limit.Agents, s.Current.Agents)
		limit.WIPLimit = min(limit.WIPLimit, max(1, s.InProgress))
		reasons = append(reasons, fmt.Sprintf("check run time %s exceeds %.1f x baseline %s with %d cards in progress: no new cards offered",
			s.Check.RunTime.Round(time.Second), p.RunInflation, s.Check.BaselineRun.Round(time.Second), s.InProgress))
	}
	return limit, reasons
}

// CheckStatsAPI is the slice of the station client that reads check timings.
type CheckStatsAPI interface {
	CheckStats(ctx context.Context, since, check, commit string) ([]cistats.CheckSummary, error)
}

// ReadCheckLoad summarises the line's checks: the median across the checks
// with the most executions in each window, since one slot serves them all.
func ReadCheckLoad(ctx context.Context, api CheckStatsAPI) (CheckLoad, error) {
	recent, err := api.CheckStats(ctx, checkLoadRecent, "", "")
	if err != nil {
		return CheckLoad{}, fmt.Errorf("check stats since %s: %w", checkLoadRecent, err)
	}
	baseline, err := api.CheckStats(ctx, checkLoadBaseline, "", "")
	if err != nil {
		return CheckLoad{}, fmt.Errorf("check stats since %s: %w", checkLoadBaseline, err)
	}
	r, b := busiestCheck(recent), busiestCheck(baseline)
	return CheckLoad{
		QueueWait:   time.Duration(r.QueueP50MS) * time.Millisecond,
		RunTime:     time.Duration(r.RunP50MS) * time.Millisecond,
		BaselineRun: time.Duration(b.RunP50MS) * time.Millisecond,
	}, nil
}

func busiestCheck(sums []cistats.CheckSummary) cistats.CheckSummary {
	var best cistats.CheckSummary
	for _, s := range sums {
		if s.Executions > best.Executions {
			best = s
		}
	}
	return best
}
