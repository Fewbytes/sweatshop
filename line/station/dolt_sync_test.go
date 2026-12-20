package station

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/linestore"
)

func doltSyncRig(t *testing.T, cards Cards, now *time.Time) (srv *Server, viceroy, maker Client) {
	t.Helper()
	srv = &Server{
		Stations: []*Station{{Name: "v", Role: "viceroy", Token: "vt"}, {Name: "m", Role: "maker", Token: "mt"}},
		Cards:    cards,
		Store:    openTestStore(t),
		Clock:    func() time.Time { return *now },
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, Client{URL: ts.URL, Token: "vt"}, Client{URL: ts.URL, Token: "mt"}
}

func TestViceroyDoltSyncReportsResultRecordsEventAndIsRateLimited(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	f := &fakeCards{}
	srv, viceroy, _ := doltSyncRig(t, f, &now)

	res, err := viceroy.DoltSync(ctx)
	if err != nil || res != (DoltSyncResult{Pull: "pulled 2", Push: "pushed 1"}) {
		t.Fatalf("DoltSync = %+v, %v; want the pull and push output", res, err)
	}
	events, err := srv.Store.Events(ctx, linestore.EventFilter{Station: "v"})
	if err != nil || len(events) != 1 || events[0].Kind != linestore.EventDoltSync || !strings.Contains(events[0].Detail, "pulled 2") {
		t.Fatalf("events = %+v, %v; want one dolt-sync event by v", events, err)
	}

	if _, err := viceroy.DoltSync(ctx); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("second sync right away: %v; want 429", err)
	}
	now = now.Add(doltSyncMinInterval)
	if _, err := viceroy.DoltSync(ctx); err != nil {
		t.Fatalf("sync after the interval: %v", err)
	}
	if got := strings.Count(strings.Join(f.calls, ","), "dolt sync"); got != 2 {
		t.Fatalf("dolt ran %d times, want 2 (the rate-limited call must not reach it)", got)
	}
}

func TestMakerCannotTriggerDoltSync(t *testing.T) {
	now := time.Now()
	f := &fakeCards{}
	_, _, maker := doltSyncRig(t, f, &now)
	if _, err := maker.DoltSync(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("maker DoltSync: %v; want 403", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("dolt ran for a maker: %v", f.calls)
	}
}

// fakeBd installs a bd that prints a line per dolt subcommand and fails the
// subcommand named in failOn with message, recording its argv in the
// returned file.
func fakeBd(t *testing.T, failOn, message string) (argvFile string) {
	t.Helper()
	bin := t.TempDir()
	argvFile = filepath.Join(bin, "argv")
	script := "#!/bin/sh\necho \"$@\" >> " + argvFile + "\n" +
		"if [ \"$2\" = \"" + failOn + "\" ]; then echo '" + message + "' >&2; exit 1; fi\n" +
		"echo \"$2 ok\"\n"
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return argvFile
}

func TestBeadsDoltSyncPullsThenPushesWithoutForce(t *testing.T) {
	argv := fakeBd(t, "none", "")
	res, err := (BeadsCards{Dir: t.TempDir()}).DoltSync(context.Background())
	if err != nil || res != (DoltSyncResult{Pull: "pull ok", Push: "push ok"}) {
		t.Fatalf("DoltSync = %+v, %v", res, err)
	}
	got, _ := os.ReadFile(argv)
	if want := "dolt pull\ndolt push\n"; string(got) != want {
		t.Fatalf("bd argv %q, want %q", got, want)
	}
}

func TestDoltSyncConflictIsReportedAndSkipsPush(t *testing.T) {
	ctx := context.Background()
	argv := fakeBd(t, "pull", "merge conflict in issues")
	now := time.Now()
	srv, viceroy, _ := doltSyncRig(t, BeadsCards{Dir: t.TempDir()}, &now)

	_, err := viceroy.DoltSync(ctx)
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "merge conflict in issues") {
		t.Fatalf("DoltSync = %v; want 409 carrying bd's conflict message", err)
	}
	if got, _ := os.ReadFile(argv); string(got) != "dolt pull\n" {
		t.Fatalf("bd argv %q; a conflicted pull must not be followed by a push", got)
	}
	events, err := srv.Store.Events(ctx, linestore.EventFilter{})
	if err != nil || len(events) != 1 || !strings.Contains(events[0].Detail, "merge conflict") {
		t.Fatalf("events = %+v, %v; want the failed attempt recorded", events, err)
	}
}
