package station

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/citime"
	"github.com/Fewbytes/sweatshop/line/report"
)

// labelledCards is a Cards fake that remembers created cards, their labels and
// their status, so a second filing can see the first.
type labelledCards struct {
	fakeCards
	cards []labelledCard
}

type labelledCard struct {
	ID, Title, Status string
	Labels            []string
}

func (l *labelledCards) Create(_ context.Context, c NewCard) (json.RawMessage, error) {
	l.cards = append(l.cards, labelledCard{ID: "ci-" + string(rune('a'+len(l.cards))), Title: c.Title, Status: "open"})
	return json.Marshal(map[string]string{"id": l.cards[len(l.cards)-1].ID})
}

func (l *labelledCards) AddLabel(_ context.Context, id, label string) error {
	for i := range l.cards {
		if l.cards[i].ID == id {
			l.cards[i].Labels = append(l.cards[i].Labels, label)
		}
	}
	return nil
}

func (l *labelledCards) List(_ context.Context, f ListFilter) (json.RawMessage, error) {
	out := []map[string]string{}
	for _, c := range l.cards {
		if slices.Contains(c.Labels, f.Label) {
			out = append(out, map[string]string{"id": c.ID, "status": c.Status})
		}
	}
	return json.Marshal(out)
}

// seedSlowCI records six line runs of 20 to 32 minutes in the last day, which
// miss every default CI-time target, and one run a week before.
func seedSlowCI(t *testing.T, r *kaizenRig) {
	t.Helper()
	now := time.Now()
	for i, d := range []time.Duration{20, 20, 20, 20, 32, 32} {
		st := report.Stats{RunID: "r", Passed: true, DurationMS: (d * time.Minute).Milliseconds(), StartedAt: now.Add(-time.Duration(i+1) * time.Hour)}
		if err := r.srv.Store.RecordRun(context.Background(), st); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKaizenFilesOneCITimeCardPerMissedCauseAndNoDuplicateWhileOneIsOpen(t *testing.T) {
	r := newSignalsRig(t)
	cards := &labelledCards{}
	r.srv.Cards = cards
	seedSlowCI(t, r)
	ctx := context.Background()

	rep, err := r.kaizen.KaizenCITime(ctx)
	if err != nil || len(rep.Findings) != 3 {
		t.Fatalf("report = %+v, %v; want three missed causes", rep.Findings, err)
	}
	first, err := r.kaizen.FileKaizenCITimeCards(ctx)
	if err != nil || len(first.Filed) != 3 || len(first.Skipped) != 0 {
		t.Fatalf("first filing = %+v, %v", first, err)
	}
	for _, c := range cards.cards {
		if !slices.Contains(c.Labels, citime.Label) || len(c.Labels) != 2 || !strings.HasPrefix(c.Labels[1], citime.LabelPrefix) {
			t.Errorf("card %s labels = %v, want ci-time and its cause", c.ID, c.Labels)
		}
	}
	second, err := r.kaizen.FileKaizenCITimeCards(ctx)
	if err != nil || len(second.Filed) != 0 || len(second.Skipped) != 3 || len(cards.cards) != 3 {
		t.Fatalf("second filing = %+v, %v; cards %d", second, err, len(cards.cards))
	}
	cards.cards[0].Status = "closed"
	third, err := r.kaizen.FileKaizenCITimeCards(ctx)
	if err != nil || len(third.Filed) != 1 || third.Filed[0].Cause != citime.CauseSlowMedian || len(cards.cards) != 4 {
		t.Fatalf("after closing one card, filing = %+v, %v", third, err)
	}
}

func TestCITimeRoutesAreForTheKaizenRoleOnly(t *testing.T) {
	r := newSignalsRig(t)
	r.srv.Cards = &labelledCards{}
	if _, err := r.mkr.KaizenCITime(context.Background()); err == nil || !strings.Contains(err.Error(), "may not read") {
		t.Fatalf("maker read: %v", err)
	}
	if _, err := r.mkr.FileKaizenCITimeCards(context.Background()); err == nil || !strings.Contains(err.Error(), "may not file") {
		t.Fatalf("maker file: %v", err)
	}
}
