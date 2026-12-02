package station

import (
	"context"
	"fmt"
	"log"
	"time"
)

// CheckWatchInterval is how often CheckWatch looks at the running checks.
const CheckWatchInterval = time.Minute

// CheckWatch posts to the channel once when a running check passes its
// checks.warn_after, while there is still time before the timeout cuts it.
type CheckWatch struct {
	Server   *Server
	Announce func(ctx context.Context, text string) error
}

// Check warns about each check that has run past its warn-after since the last
// Check. A failed post is logged and not retried: the warning is advice, and a
// repeat would be noise once the check is further along.
func (w *CheckWatch) Check(ctx context.Context, now time.Time) error {
	var firstErr error
	for _, c := range w.Server.running.TakeOverdue(now) {
		text := fmt.Sprintf("check %s on %s (%s) has run %s of its %s timeout",
			c.Check, c.Commit[:min(12, len(c.Commit))], c.Holder, c.Age(now).Round(time.Second), c.Timeout)
		if err := w.Announce(ctx, text); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("announce %q: %w", text, err)
		}
	}
	return firstErr
}

// Run checks every CheckWatchInterval until ctx ends.
func (w *CheckWatch) Run(ctx context.Context) {
	t := time.NewTicker(CheckWatchInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if err := w.Check(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("check watch: %v", err)
			}
		}
	}
}
