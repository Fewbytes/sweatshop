package station

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// treeCards answers List by parent and Show by id for a small epic tree.
type treeCards struct {
	epicShowCards
	children map[string]string // parent -> JSON array of card summaries
}

func (f *treeCards) List(_ context.Context, l ListFilter) (json.RawMessage, error) {
	if s, ok := f.children[l.Parent]; ok {
		return json.RawMessage(s), f.rec("list parent=" + l.Parent)
	}
	return json.RawMessage(`[]`), f.rec("list parent=" + l.Parent)
}

func newTree() *treeCards {
	return &treeCards{
		epicShowCards: epicShowCards{shows: map[string]string{
			"x-3":   `{"issue_type":"epic","status":"open"}`,
			"x-3.1": `{"issue_type":"task","status":"open"}`,
		}},
		children: map[string]string{
			"x-3":   `[{"id":"x-3.1"},{"id":"x-3.2","labels":["line"]}]`,
			"x-3.1": `[{"id":"x-3.1.1"}]`,
		},
	}
}

func TestKingApprovesAnEpicsOpenChildrenInOneMessage(t *testing.T) {
	cards := newTree()
	ch, fd := newChan(t, cards)
	ctx := context.Background()
	fd.add("1", "5", "x")
	_ = ch.Poll(ctx)
	fd.add("2", "5", "approve children of x-3") // stranger
	fd.add("3", kingID, "approve children of x-3")
	if err := ch.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	calls := strings.Join(cards.calls, "|")
	for _, want := range []string{
		"comment x-3.1 approved by the king (discord message 3, children of x-3)",
		"comment x-3.1.1 approved by the king (discord message 3, children of x-3)",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in %v", want, cards.calls)
		}
	}
	if strings.Contains(calls, "label x-3.2") || strings.Contains(calls, "message 2") {
		t.Errorf("approved an already-approved card or a stranger's request: %v", cards.calls)
	}
	if len(fd.posted) != 1 || !strings.Contains(fd.posted[0], "x-3.1 x-3.1.1") {
		t.Fatalf("reply %v", fd.posted)
	}
}

func TestPreApprovalCoversNewCardsUnderTheEpicUntilItExpires(t *testing.T) {
	cards := newTree()
	cards.shows["x-3.9"] = `{"issue_type":"task"}`
	cards.shows["x-4.1"] = `{"issue_type":"task"}`
	cards.shows["x-4"] = `{"issue_type":"epic","status":"open"}`
	ch, fd := newChan(t, cards)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ch.Epics = &EpicApprovals{Path: filepath.Join(t.TempDir(), "approved-epics.json"), Now: func() time.Time { return now }}
	ctx := context.Background()
	fd.add("1", "5", "x")
	_ = ch.Poll(ctx)
	fd.add("2", "5", "approve new cards under x-3 for 2h")      // stranger
	fd.add("3", kingID, "approve new cards under x-3.1 for 2h") // not an epic
	fd.add("4", kingID, "approve new cards under x-3 for 73h")  // over the cap
	fd.add("5", kingID, "approve new cards under x-3 for 2h")
	if err := ch.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fd.posted) != 3 || !strings.Contains(fd.posted[0], "not an epic") || !strings.Contains(fd.posted[1], "cannot pre-approve") || !strings.Contains(fd.posted[2], "go straight onto the line") {
		t.Fatalf("replies %v", fd.posted)
	}
	srv, _, v, _ := cardsRig(t, cards)
	srv.Epics = ch.Epics
	offered := func(id string) bool {
		out, err := v.CardOffer(ctx, id)
		var got Offer
		if err != nil || json.Unmarshal(out, &got) != nil {
			t.Fatalf("offer %s: %s %v", id, out, err)
		}
		return got.Offered
	}
	if !offered("x-3.9") {
		t.Error("new card under the pre-approved epic was not put on the line")
	}
	if offered("x-4.1") {
		t.Error("card under another epic was put on the line")
	}
	if offered("x-3") {
		t.Error("the epic itself was put on the line")
	}
	now = now.Add(2 * time.Hour)
	if offered("x-3.9") {
		t.Error("card was put on the line after the pre-approval expired")
	}
}
