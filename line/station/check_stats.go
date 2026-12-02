package station

import (
	"net/http"
	"time"

	"github.com/Fewbytes/sweatshop/line/cistats"
)

// checkStats serves GET /v1/ci/stats?since=&check=&commit= (a
// []cistats.CheckSummary as JSON): per-check run counts, failure rate,
// duration percentiles, queue wait and run time (told apart), timeouts, stage
// timings and flaky commits, read-only for every station.
func (s *Server) checkStats(w http.ResponseWriter, r *http.Request) (string, error) {
	if s.Store == nil {
		return "", fail(http.StatusServiceUnavailable, "no run store")
	}
	q := r.URL.Query()
	since, err := sinceQuery(q, time.Now())
	if err != nil {
		return "", err
	}
	rows, err := s.Store.Checks(r.Context())
	if err != nil {
		return "", err
	}
	runs, err := s.Store.CheckRuns(r.Context())
	if err != nil {
		return "", err
	}
	filter := cistats.CheckFilter{Since: since, Check: q.Get("check"), Commit: q.Get("commit")}
	sums := cistats.WithTimings(cistats.ComputeChecks(rows, filter), runs, filter)
	writeJSON(w, http.StatusOK, sums)
	return "ci stats", nil
}
