package station

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/linestore"
)

// doltSyncMinInterval is the least time between two Dolt syncs: the upstream
// is a remote the line must not hammer, and a sync is cheap to repeat later.
const doltSyncMinInterval = time.Minute

// doltConflictRe matches how bd and Dolt report a merge conflict or a
// rejected (non fast-forward) push.
var doltConflictRe = regexp.MustCompile(`(?i)conflict|non-fast-forward|not a fast-forward|rejected`)

// DoltSyncResult is what a Dolt sync reported: the output of the pull, then of
// the push, verbatim.
type DoltSyncResult struct {
	Pull string `json:"pull"`
	Push string `json:"push"`
}

// DoltSync pulls the cards' Dolt database from its upstream, then pushes the
// line's writes, never forcing. A conflict or rejected push is a 409 carrying
// bd's message; the push is skipped after a failed pull.
func (b BeadsCards) DoltSync(ctx context.Context) (DoltSyncResult, error) {
	var res DoltSyncResult
	pull, err := b.bd(ctx, "dolt", "pull")
	if err != nil {
		return res, doltSyncError(err)
	}
	res.Pull = strings.TrimSpace(string(pull))
	push, err := b.bd(ctx, "dolt", "push")
	if err != nil {
		return res, doltSyncError(err)
	}
	res.Push = strings.TrimSpace(string(push))
	return res, nil
}

func doltSyncError(err error) error {
	if doltConflictRe.MatchString(err.Error()) {
		return fail(http.StatusConflict, "%s", err.Error())
	}
	return err
}

// routeDoltSync serves POST /v1/dolt/sync, viceroy only: a Dolt pull then
// push of the card database. Calls are serialised so Dolt never runs two
// operations at once, and a call within doltSyncMinInterval of the last
// attempt gets 429. Each attempt is recorded as a dolt-sync event.
func (s *Server) routeDoltSync(w http.ResponseWriter, r *http.Request, st *Station) (string, error) {
	if err := requireMethod(w, r, http.MethodPost); err != nil {
		return "", err
	}
	if st.Role != viceroyRole {
		return "", fail(http.StatusForbidden, "role %q may not sync the card database", st.Role)
	}
	if s.Cards == nil {
		return "", fail(http.StatusServiceUnavailable, "no card tracker")
	}
	ctx := r.Context()
	s.doltSyncMu.Lock()
	defer s.doltSyncMu.Unlock()
	now := s.now()
	if wait := s.doltSyncedAt.Add(doltSyncMinInterval).Sub(now); !s.doltSyncedAt.IsZero() && wait > 0 {
		return "", fail(http.StatusTooManyRequests, "dolt sync ran %s ago; retry in %s", now.Sub(s.doltSyncedAt).Round(time.Second), wait.Round(time.Second))
	}
	s.doltSyncedAt = now
	res, err := s.Cards.DoltSync(ctx)
	if err != nil {
		s.recordEvent(ctx, st, linestore.EventDoltSync, "", "failed: "+err.Error())
		return "", err
	}
	s.recordEvent(ctx, st, linestore.EventDoltSync, "", "pull: "+res.Pull+"; push: "+res.Push)
	writeJSON(w, http.StatusOK, res)
	return "dolt sync", nil
}

// DoltSync triggers a Dolt pull then push of the line's card database
// (viceroy only) and returns what each step reported.
func (c Client) DoltSync(ctx context.Context) (DoltSyncResult, error) {
	var res DoltSyncResult
	data, err := c.postJSON(ctx, "/v1/dolt/sync", struct{}{})
	if err != nil {
		return res, err
	}
	err = json.Unmarshal(data, &res)
	return res, err
}
