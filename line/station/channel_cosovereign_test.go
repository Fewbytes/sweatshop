package station

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const coKingID = "746"

// TestEachCoSovereignApprovesByMessageReactionAndSlashCommand proves that every
// listed king holds approval authority through all three routes, and that an
// author outside the list holds none.
func TestEachCoSovereignApprovesByMessageReactionAndSlashCommand(t *testing.T) {
	ctx := context.Background()
	for _, king := range []string{kingID, coKingID} {
		cards := &fakeCards{}
		ch, fg := newGatewayChan(t, proposedCards{fakeCards: cards, all: `[{"id":"x-1"},{"id":"x-2"},{"id":"x-3"}]`})
		ch.Kings = []string{kingID, coKingID}

		fg.add("200", "999", "Please approve x-2.")
		if err := ch.Poll(ctx); err != nil { // learn the bot's ID; history is not replayed
			t.Fatal(err)
		}

		fg.add("201", king, "approve x-1")
		if err := ch.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(cards.calls, "|"); !strings.Contains(got, "comment x-1 approved by the king") {
			t.Fatalf("king %s message approval: calls %q", king, got)
		}

		reaction, _ := json.Marshal(map[string]any{"user_id": king, "channel_id": "555", "message_id": "200", "emoji": map[string]string{"name": "✅"}})
		ch.gatewayReaction(ctx, reaction)
		if got := strings.Join(cards.calls, "|"); !strings.Contains(got, "comment x-2 approved by the king (discord reaction") {
			t.Fatalf("king %s reaction approval: calls %q", king, got)
		}

		slash, _ := json.Marshal(map[string]any{
			"id": "I1", "token": "tk", "type": interactionApplicationCommand, "channel_id": "555",
			"member": map[string]any{"user": map[string]string{"id": king}},
			"data":   map[string]any{"name": "approve", "options": []map[string]any{{"name": "card", "value": "x-3"}}},
		})
		ch.gatewayInteraction(ctx, slash)
		if got := strings.Join(cards.calls, "|"); !strings.Contains(got, "comment x-3 approved by the king (discord interaction") {
			t.Fatalf("king %s slash approval: calls %q", king, got)
		}
	}
}

func TestUnlistedAuthorIsNotAKingBesideCoSovereigns(t *testing.T) {
	ch := &Channel{Kings: []string{kingID, coKingID}}
	for _, id := range []string{"", "666"} {
		if ch.isKing(id) {
			t.Fatalf("%q must not be a king", id)
		}
	}
	for _, id := range ch.Kings {
		if !ch.isKing(id) {
			t.Fatalf("%q must be a king", id)
		}
	}
}
