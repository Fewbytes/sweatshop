package station

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/linestore"
)

// ownerRig is cardsRig plus an owner station "laptop" and an event store.
func ownerRig(t *testing.T, f *fakeCards) (srv *Server, owner, viceroy, maker Client) {
	t.Helper()
	srv, ts, viceroy, maker := cardsRig(t, f)
	srv.Stations = append(srv.Stations, &Station{Name: "laptop", Role: ownerRole, AgentID: "king-laptop", Token: "ot"})
	srv.Store = openTestStore(t)
	return srv, Client{URL: ts.URL, Token: "ot"}, viceroy, maker
}

func requireForbidden(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("%s: want 403, got %v", what, err)
	}
}

func TestOwnerRightsTable(t *testing.T) {
	ctx := context.Background()
	prio := 1
	title := "new title"
	f := &fakeCards{show: `{"id":"x-1","issue_type":"task","labels":[]}`}
	_, owner, viceroy, maker := ownerRig(t, f)

	actions := []struct {
		name     string
		act      func(c Client) error
		ownerOK  bool
		shared   bool // other roles have their own, narrower right to it
		wantCall string
	}{
		{"create", func(c Client) error {
			_, err := c.CardCreate(ctx, NewCard{Title: "t", Type: "task", Priority: 2, Parent: "x-1", Acceptance: "a", Labels: []string{"scope:docs"}, BlockedBy: []string{"x-3"}, Blocks: []string{"x-4"}})
			return err
		}, true, false, "create t"},
		{"comment", func(c Client) error { _, err := c.CardComment(ctx, "x-5", "hi"); return err }, true, true, "comment x-5 hi"},
		{"label line", func(c Client) error { return c.CardLabels(ctx, "x-5", LabelChange{Add: []string{"line"}}) }, true, false, "label x-5 line"},
		{"unlabel scope", func(c Client) error { return c.CardLabels(ctx, "x-5", LabelChange{Remove: []string{"scope:docs"}}) }, true, false, "unlabel x-5 scope:docs"},
		{"update", func(c Client) error { return c.CardUpdate(ctx, "x-5", CardUpdate{Title: &title, Priority: &prio}) }, true, false, "update x-5 new title 1"},
		{"close", func(c Client) error { return c.CardClose(ctx, "x-5", "done") }, true, true, "close x-5 king-laptop done"},
		{"reopen", func(c Client) error { return c.CardReopen(ctx, "x-5", "again") }, true, false, "reopen x-5 king-laptop again"},
		{"dep", func(c Client) error { return c.CardDepend(ctx, "x-5", "x-6") }, true, false, "dep x-5 blocked-by x-6"},
		{"approve", func(c Client) error { return c.CardApprove(ctx, "x-5") }, true, false, "label x-5 line"},
		{"list", func(c Client) error {
			_, err := c.CardsList(ctx, ListFilter{Status: "open", Label: "line", Parent: "x-1", Ready: true})
			return err
		}, true, true, "list open/line/x-1"},
		{"show", func(c Client) error { _, err := c.CardShow(ctx, "x-5"); return err }, true, true, "show x-5"},
	}
	for _, a := range actions {
		f.calls = nil
		if err := a.act(owner); err != nil {
			t.Errorf("owner %s: %v", a.name, err)
		} else if !slices.Contains(f.calls, a.wantCall) {
			t.Errorf("owner %s: calls %q lack %q", a.name, f.calls, a.wantCall)
		}
		if a.shared {
			continue
		}
		f.calls = nil
		requireForbidden(t, "viceroy "+a.name, a.act(viceroy))
		requireForbidden(t, "maker "+a.name, a.act(maker))
		if len(f.calls) != 0 {
			t.Errorf("%s by viceroy or maker reached the cards: %q", a.name, f.calls)
		}
	}
}

func TestOwnerCreateWiresDependenciesBothWays(t *testing.T) {
	f := &fakeCards{}
	_, owner, _, _ := ownerRig(t, f)
	if _, err := owner.CardCreate(context.Background(), NewCard{Title: "t", Type: "task", BlockedBy: []string{"x-3"}, Blocks: []string{"x-4"}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"dep x-2 blocked-by x-3", "dep x-4 blocked-by x-2"} {
		if !slices.Contains(f.calls, want) {
			t.Errorf("calls %q lack %q", f.calls, want)
		}
	}
	if !slices.Equal(f.last.Labels, nil) || f.last.Approve {
		t.Errorf("create passed %+v", f.last)
	}
}

func TestViceroyCreateWithOwnerFieldsRefused(t *testing.T) {
	f := &fakeCards{}
	_, _, viceroy, _ := ownerRig(t, f)
	for _, nc := range []NewCard{
		{Title: "t", Type: "task", Approve: true},
		{Title: "t", Type: "task", Labels: []string{"line"}},
		{Title: "t", Type: "task", Blocks: []string{"x-1"}},
	} {
		_, err := viceroy.CardCreate(context.Background(), nc)
		requireForbidden(t, "viceroy create", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("refused creates reached the cards: %q", f.calls)
	}
}

func TestOwnerApprovalIsAuditedWithItsSource(t *testing.T) {
	ctx := context.Background()
	f := &fakeCards{show: `{"id":"x-1","issue_type":"task"}`}
	_, owner, viceroy, _ := ownerRig(t, f)

	if _, err := owner.CardCreate(ctx, NewCard{Title: "t", Type: "task", Approve: true}); err != nil {
		t.Fatal(err)
	}
	if err := owner.CardApprove(ctx, "x-1"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"label x-2 line", "comment x-2 approved by the owner (owner token laptop)", "label x-1 line"} {
		if !slices.Contains(f.calls, want) {
			t.Errorf("calls %q lack %q", f.calls, want)
		}
	}
	events, err := viceroy.Events(ctx, "", "", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	var approvals []string
	for _, e := range events {
		if e.Kind == linestore.EventApprove {
			approvals = append(approvals, e.Card+": "+e.Detail)
		}
	}
	want := []string{"x-2: owner token laptop", "x-1: owner token laptop"}
	if !slices.Equal(approvals, want) {
		t.Errorf("approve events = %q, want %q", approvals, want)
	}
}

func TestOwnerUpdateRejectsEmptyAndInvalid(t *testing.T) {
	_, owner, _, _ := ownerRig(t, &fakeCards{})
	bad, empty := 9, ""
	for name, u := range map[string]CardUpdate{"nothing": {}, "priority": {Priority: &bad}, "title": {Title: &empty}} {
		if err := owner.CardUpdate(context.Background(), "x-1", u); err == nil || !strings.Contains(err.Error(), "400") {
			t.Errorf("%s: want 400, got %v", name, err)
		}
	}
}

func TestOwnerMemoriesRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := &fakeCards{}
	_, owner, viceroy, _ := ownerRig(t, f)

	for _, n := range []MemoryNote{{"build", "use just ci"}, {"deploy", "ask the king"}, {"build", "use just ci, then merge"}} {
		if err := owner.MemoryRemember(ctx, n.Key, n.Insight); err != nil {
			t.Fatal(err)
		}
	}
	out, err := owner.Memories(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]string
	if err := json.Unmarshal(out, &all); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"build": "use just ci, then merge", "deploy": "ask the king"}; !maps.Equal(all, want) {
		t.Errorf("memories = %v, want %v (the second remember of build updates it)", all, want)
	}
	if out, _ = owner.Memories(ctx, "king"); !strings.Contains(string(out), "deploy") || strings.Contains(string(out), "build") {
		t.Errorf("search king = %s, want only deploy", out)
	}
	if err := owner.MemoryForget(ctx, "build"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.memories["build"]; ok || len(f.memories) != 1 {
		t.Errorf("memories after forget = %v, want only deploy", f.memories)
	}
	events, err := viceroy.Events(ctx, "", "", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		if e.Kind == linestore.EventRemember || e.Kind == linestore.EventForget {
			kinds = append(kinds, string(e.Kind)+" "+e.Detail)
		}
	}
	if want := []string{"remember build", "remember deploy", "remember build", "forget build"}; !slices.Equal(kinds, want) {
		t.Errorf("events = %q, want %q", kinds, want)
	}
}

func TestMemoriesAreOwnerOnlyAndValidated(t *testing.T) {
	ctx := context.Background()
	f := &fakeCards{}
	_, owner, viceroy, maker := ownerRig(t, f)
	for name, c := range map[string]Client{"viceroy": viceroy, "maker": maker} {
		requireForbidden(t, name+" remember", c.MemoryRemember(ctx, "k", "v"))
		_, err := c.Memories(ctx, "")
		requireForbidden(t, name+" list", err)
		requireForbidden(t, name+" forget", c.MemoryForget(ctx, "k"))
	}
	for _, bad := range []MemoryNote{{"", "v"}, {"has space", "v"}, {"-k", ""}, {"k", " "}} {
		if err := owner.MemoryRemember(ctx, bad.Key, bad.Insight); err == nil || !strings.Contains(err.Error(), "400") {
			t.Errorf("remember %+v: want 400, got %v", bad, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("refused memory requests reached the cards: %q", f.calls)
	}
}
