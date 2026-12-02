package station

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/linestore"
)

const (
	// syncRemoteMaster is where the viceroy's clone keeps the master it last
	// synced; its history is the base of the next bundle.
	syncRemoteMaster   = "refs/remotes/origin/master"
	syncRemotePrefix   = "refs/remotes/origin/"
	syncBundleHeadsRef = "refs/heads/master"
)

// routeSync serves GET /v1/sync?have=COMMIT, viceroy only: master as a git
// bundle, so the viceroy refreshes its read-only clone without a git
// credential. The bundle omits the history of have when the line knows it
// as an ancestor of master (the hint is an optimisation, so any other value
// gets the full history). 204 means have is already master. Each call is
// recorded as a sync event under the caller's name. The card database needs
// no route of its own: the cards routes already serve it to the viceroy.
func (s *Server) routeSync(w http.ResponseWriter, r *http.Request, st *Station) (string, error) {
	if st.Role != viceroyRole {
		return "", fail(http.StatusForbidden, "role %q may not sync master", st.Role)
	}
	ctx := r.Context()
	repo := s.Guard.Repo
	master, err := repo.Ref(ctx, s.Guard.Ref)
	if err != nil {
		return "", err
	}
	base := ""
	if have := r.URL.Query().Get("have"); have != "" {
		if !fullHex.MatchString(have) {
			return "", fail(http.StatusBadRequest, "have must be a full commit id, got %q", have)
		}
		if known, err := repo.IsAncestor(ctx, have, master); err == nil && known {
			base = have
		}
	}
	dir, err := os.MkdirTemp(st.StateDir, "sync-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "master.bundle")
	err = repo.CreateBundle(ctx, path, syncBundleHeadsRef, master, base)
	if errors.Is(err, gitx.ErrNothingToBundle) {
		s.recordEvent(ctx, st, linestore.EventSync, "", "master "+master+" unchanged")
		w.WriteHeader(http.StatusNoContent)
		return "sync: up to date", nil
	}
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	s.recordEvent(ctx, st, linestore.EventSync, "", "master "+master)
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, f); err != nil {
		return "", fmt.Errorf("send master bundle: %w", err)
	}
	return "sync: master " + master, nil
}

// SyncMaster refreshes the clone in repoDir to the line's current master and
// returns that commit. Viceroy only. The clone's working tree is replaced, so
// it must not hold edits worth keeping.
func (c Client) SyncMaster(ctx context.Context, repoDir string) (string, error) {
	repo := gitx.Repo{Dir: repoDir}
	have := ""
	known, err := repo.RefExists(ctx, syncRemoteMaster)
	if err != nil {
		return "", err
	}
	if known {
		if have, err = repo.Ref(ctx, syncRemoteMaster); err != nil {
			return "", err
		}
	}
	q := url.Values{}
	if have != "" {
		q.Set("have", have)
	}
	data, err := c.do(ctx, http.MethodGet, "/v1/sync", q, nil, nil)
	if err != nil {
		return "", err
	}
	if len(data) > 0 {
		dir, err := os.MkdirTemp("", "sweatshop-sync-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "master.bundle")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return "", err
		}
		if err := repo.FetchBundle(ctx, path, syncRemotePrefix, false, "+"+syncBundleHeadsRef+":"+syncRemoteMaster); err != nil {
			return "", err
		}
	}
	master, err := repo.Ref(ctx, syncRemoteMaster)
	if err != nil {
		return "", fmt.Errorf("the line sent no master and %s is not in %s: %w", syncRemoteMaster, repoDir, err)
	}
	if err := repo.CheckoutForce(ctx, master); err != nil {
		return "", err
	}
	return master, nil
}
