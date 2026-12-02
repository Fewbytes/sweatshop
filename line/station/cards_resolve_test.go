package station

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/linestore"
)

// resolveRig is a line with a maker "m" holding card x-1, whose master has one commit.
func resolveRig(t *testing.T, cardJSON string) (*syncRig, *fakeCards, string) {
	t.Helper()
	r := newSyncRig(t)
	f := &fakeCards{show: cardJSON}
	r.srv.Cards = f
	r.srv.Stations[1].AgentID = "m"
	master, err := r.master.Commit(context.Background(), "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return r, f, master
}

func TestResolveClosesCardWhoseWorkIsOnMasterAndLabelsAndRecordsIt(t *testing.T) {
	r, f, master := resolveRig(t, `[{"id":"x-1","assignee":"m"}]`)
	ctx := context.Background()
	if err := r.maker.CardResolve(ctx, "x-1", master, "landed in an earlier card"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.labels, LabelResolvedNoop) || !slices.Contains(f.calls, "close x-1 m resolved: landed in an earlier card (work in "+master+")") {
		t.Fatalf("calls %q labels %q: want the card closed and labelled %s", f.calls, f.labels, LabelResolvedNoop)
	}
	events, err := r.viceroy.Events(ctx, "", "x-1", "")
	if err != nil || len(events) != 1 || events[0].Kind != linestore.EventResolve || !strings.Contains(events[0].Detail, master) {
		t.Fatalf("events = %+v, %v; want one resolve event naming the commit", events, err)
	}
}

func TestResolveRefusesCommitNotOnMasterAndBareReasonOnOrdinaryCard(t *testing.T) {
	r, f, master := resolveRig(t, `[{"id":"x-1","assignee":"m"}]`)
	ctx := context.Background()
	unknown := strings.Repeat("a", 40)
	for name, commit := range map[string]string{"unknown commit": unknown, "abbreviated": master[:8], "no commit on ordinary card": ""} {
		if err := r.maker.CardResolve(ctx, "x-1", commit, "done"); err == nil {
			t.Fatalf("%s: resolve accepted", name)
		}
	}
	if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "close ") }) || len(f.labels) != 0 {
		t.Fatalf("calls %q labels %q: a refused resolve must not touch the card", f.calls, f.labels)
	}
}

func TestResolveAcceptsReasonAloneOnlyOnVerificationCard(t *testing.T) {
	r, f, _ := resolveRig(t, `[{"id":"x-1","assignee":"m","labels":["line-resolved-noop"]}]`)
	if err := r.maker.CardResolve(context.Background(), "x-1", "", "evidence posted in comment 3"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "close x-1 m resolved: evidence posted in comment 3") {
		t.Fatalf("calls %q lack the close", f.calls)
	}
}

func TestResolveRefusesCardHeldByAnotherAgent(t *testing.T) {
	r, f, master := resolveRig(t, `[{"id":"x-1","assignee":"someone-else"}]`)
	if err := r.maker.CardResolve(context.Background(), "x-1", master, "done"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want 403", err)
	}
	if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "close ") }) {
		t.Fatalf("calls %q: closed a card the maker does not hold", f.calls)
	}
}
