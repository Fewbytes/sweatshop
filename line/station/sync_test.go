package station

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/gitx/gittest"
)

// syncRig is a line whose master is the work tree in master.Dir, and a
// viceroy whose read-only clone was checked out at the first commit.
type syncRig struct {
	t              *testing.T
	master, clone  gitx.Repo
	srv            *Server
	viceroy, maker Client
}

func newSyncRig(t *testing.T) *syncRig {
	t.Helper()
	ctx := context.Background()
	master := gitx.Repo{Dir: t.TempDir()}
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=master"}, {"config", "user.name", "t"}, {"config", "user.email", "t@example.com"}} {
		if _, err := gittest.Git(ctx, master.Dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	r := &syncRig{t: t, master: master, clone: gitx.Repo{Dir: t.TempDir()}}
	first := r.land("a.txt", "one")
	if err := r.clone.CheckoutDetached(ctx, master, first); err != nil {
		t.Fatal(err)
	}
	r.srv = &Server{Store: openTestStore(t), Stations: []*Station{{Name: "v", Role: "viceroy", Token: "vt"}, {Name: "m", Role: "maker", Token: "mt"}}}
	r.srv.Guard.Repo = master
	r.srv.Guard.Ref = "refs/heads/master"
	ts := httptest.NewServer(r.srv)
	t.Cleanup(ts.Close)
	r.viceroy = Client{URL: ts.URL, Token: "vt"}
	r.maker = Client{URL: ts.URL, Token: "mt"}
	return r
}

// land commits name with content on the line's master and returns the commit.
func (r *syncRig) land(name, content string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.master.Dir, name), []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	ctx := context.Background()
	for _, args := range [][]string{{"add", "-A"}, {"commit", "--quiet", "-m", "land " + name}} {
		if _, err := gittest.Git(ctx, r.master.Dir, args...); err != nil {
			r.t.Fatal(err)
		}
	}
	sha, err := r.master.Commit(ctx, "HEAD")
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *syncRig) cloneFile(name string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.clone.Dir, name))
	if err != nil {
		return ""
	}
	return string(b)
}

func TestViceroySyncSeesNewlyLandedCommitAndIsRecorded(t *testing.T) {
	r := newSyncRig(t)
	ctx := context.Background()
	second := r.land("b.txt", "two")
	if got := r.cloneFile("b.txt"); got != "" {
		t.Fatalf("clone has b.txt = %q before the sync", got)
	}
	got, err := r.viceroy.SyncMaster(ctx, r.clone.Dir)
	if err != nil || got != second || r.cloneFile("b.txt") != "two" {
		t.Fatalf("first SyncMaster = %q, %v; b.txt = %q; want master %s with b.txt", got, err, r.cloneFile("b.txt"), second)
	}
	third := r.land("c.txt", "three")
	got, err = r.viceroy.SyncMaster(ctx, r.clone.Dir)
	if err != nil || got != third || r.cloneFile("c.txt") != "three" || r.cloneFile("a.txt") != "one" {
		t.Fatalf("incremental SyncMaster = %q, %v; want master %s with every file", got, err, third)
	}
	got, err = r.viceroy.SyncMaster(ctx, r.clone.Dir)
	if err != nil || got != third {
		t.Fatalf("SyncMaster with nothing new = %q, %v; want %s", got, err, third)
	}
	events, err := r.viceroy.Events(ctx, "", "", "v")
	if err != nil || len(events) != 3 || events[0].Kind != "sync" || events[1].Detail != "master "+third || events[2].Detail != "master "+third+" unchanged" {
		t.Fatalf("events = %+v, %v; want three sync events by v, the last one unchanged", events, err)
	}
}

func TestSyncRefusesEveryRoleButViceroy(t *testing.T) {
	r := newSyncRig(t)
	if _, err := r.maker.SyncMaster(context.Background(), r.clone.Dir); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("maker SyncMaster err = %v, want 403", err)
	}
}
