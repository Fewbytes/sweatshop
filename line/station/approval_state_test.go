package station

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/constitution"
)

// approvalOfEach lists the cards through the station API and returns each
// card's approval by ID.
func approvalOfEach(t *testing.T, c Client) map[string]Approval {
	t.Helper()
	out, err := c.CardsList(context.Background(), ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var cards []struct {
		ID       string   `json:"id"`
		Approval Approval `json:"approval"`
	}
	if err := json.Unmarshal(out, &cards); err != nil {
		t.Fatalf("list output %s: %v", out, err)
	}
	got := map[string]Approval{}
	for _, card := range cards {
		got[card.ID] = card.Approval
	}
	return got
}

func TestCardListAndShowReportEachApprovalState(t *testing.T) {
	cards := newTree()
	cards.shows["x-3"] = `{"issue_type":"epic","status":"open"}`
	cards.shows["x-4"] = `{"issue_type":"epic","status":"open"}`
	cards.shows["x-3.5"] = `{"id":"x-3.5","issue_type":"task","labels":["line"],"comments":[{"text":"hi"},{"text":"approved by the king (discord message 42)"}]}`
	cards.children[""] = `[
	 {"id":"x-3.5","issue_type":"task","labels":["line"]},
	 {"id":"x-3.6","issue_type":"task"},
	 {"id":"x-4.1","issue_type":"task"},
	 {"id":"x-9.1","issue_type":"chore","parent":"x-9"},
	 {"id":"x-8.1","issue_type":"task","labels":["line-proposed"]}]`
	srv, _, v, _ := cardsRig(t, cards)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	srv.Epics = &EpicApprovals{Path: filepath.Join(t.TempDir(), "approved-epics.json"), Now: func() time.Time { return now }}
	srv.Guard.Constitution.Viceroy.Delegations = append(srv.Guard.Constitution.Viceroy.Delegations,
		constitution.Delegation{Offer: "line", Inherit: true})
	if err := srv.Epics.Approve("x-3", "discord message 7"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Epics.PreApprove("x-4", "discord message 8", 2*time.Hour); err != nil {
		t.Fatal(err)
	}

	got := approvalOfEach(t, v)
	want := map[string]Approval{
		"x-3.6": {State: ApprovalEpic, Source: "x-3"},
		"x-4.1": {State: ApprovalPreApproved, Source: "discord message 8"},
		"x-9.1": {State: ApprovalDelegated, Source: "constitution"},
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("list %s approval %+v, want %+v", id, got[id], w)
		}
	}
	// list has no comments, so the king's comment is not seen there.
	if w := (Approval{State: ApprovalEpic, Source: "x-3"}); got["x-3.5"] != w {
		t.Errorf("list x-3.5 approval %+v, want %+v", got["x-3.5"], w)
	}
	if p := got["x-8.1"]; p.State != ApprovalProposed || !strings.Contains(p.Needs, "approve x-8.1") {
		t.Errorf("list x-8.1 approval %+v, want proposed naming `approve x-8.1`", p)
	}

	out, err := v.CardShow(context.Background(), "x-3.5")
	if err != nil {
		t.Fatal(err)
	}
	var shown struct{ Approval Approval }
	if err := json.Unmarshal(out, &shown); err != nil {
		t.Fatal(err)
	}
	if w := (Approval{State: ApprovalDirect, Source: "discord message 42"}); shown.Approval != w {
		t.Errorf("show x-3.5 approval %+v, want %+v", shown.Approval, w)
	}

	now = now.Add(3 * time.Hour)
	if got := approvalOfEach(t, v)["x-4.1"]; got.State != ApprovalProposed {
		t.Errorf("x-4.1 after the pre-approval window: %+v, want proposed", got)
	}
}
