package station

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Fewbytes/sweatshop/line/constitution"
)

// ApprovalState says why a card is, or is not, cleared for the line.
type ApprovalState string

const (
	// ApprovalDirect: the card carries LabelLine, set by the king's approval
	// or by an offer.
	ApprovalDirect ApprovalState = "approved"
	// ApprovalEpic: an approved, open epic above the card passes its approval
	// down through a constitution Inherit delegation.
	ApprovalEpic ApprovalState = "approved-via-epic"
	// ApprovalPreApproved: the king's pre-approval window on an ancestor epic
	// is running.
	ApprovalPreApproved ApprovalState = "pre-approved"
	// ApprovalDelegated: a constitution delegation covers the card's type or
	// parent.
	ApprovalDelegated ApprovalState = "delegated"
	// ApprovalProposed: nothing approves the card; it waits for the king.
	ApprovalProposed ApprovalState = "proposed"
)

// Approval is the "approval" field that show and list add to each card.
// Source names the channel event, epic or comment that approves the card; it
// is empty when the line label has no recorded origin, and always empty in
// list for ApprovalDirect because bd list omits comments. Needs, set only
// for ApprovalProposed, names what would approve the card.
type Approval struct {
	State  ApprovalState `json:"state"`
	Source string        `json:"source,omitempty"`
	Needs  string        `json:"needs,omitempty"`
}

const kingApprovalCommentPrefix = "approved by the king ("

// annotateApproval adds an "approval" field to every card in raw, which is
// bd's JSON object or array of cards.
func (s *Server) annotateApproval(ctx context.Context, cards Cards, raw json.RawMessage) (json.RawMessage, error) {
	var many []map[string]json.RawMessage
	isArray := json.Unmarshal(raw, &many) == nil
	if !isArray {
		var one map[string]json.RawMessage
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, fmt.Errorf("bd card: %w", err)
		}
		many = []map[string]json.RawMessage{one}
	}
	for _, card := range many {
		var issue struct {
			ID       string   `json:"id"`
			Labels   []string `json:"labels"`
			Comments []struct {
				Text string `json:"text"`
			} `json:"comments"`
		}
		cardJSON, err := json.Marshal(card)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(cardJSON, &issue); err != nil {
			return nil, fmt.Errorf("bd card: %w", err)
		}
		var comments []string
		for _, c := range issue.Comments {
			comments = append(comments, c.Text)
		}
		approval, err := s.approvalOf(ctx, cards, cardJSON, issue.ID, issue.Labels, comments)
		if err != nil {
			return nil, err
		}
		if card["approval"], err = json.Marshal(approval); err != nil {
			return nil, err
		}
	}
	if isArray {
		return json.Marshal(many)
	}
	return json.Marshal(many[0])
}

// approvalOf classifies one card. A card on the line is ApprovalDirect only
// when the king's approval comment is on it; a line label without one came
// from an offer, so the delegation that covers it is the reason.
func (s *Server) approvalOf(ctx context.Context, cards Cards, raw json.RawMessage, id string, labels, comments []string) (Approval, error) {
	onLine := slices.Contains(labels, LabelLine)
	if onLine {
		for _, text := range slices.Backward(comments) {
			if strings.HasPrefix(text, kingApprovalCommentPrefix) {
				return Approval{State: ApprovalDirect, Source: strings.TrimSuffix(strings.TrimPrefix(text, kingApprovalCommentPrefix), ")")}, nil
			}
		}
	}
	typ, ancestors := cardLineage(raw, id)
	approvedEpic, err := s.underApprovedEpic(ctx, cards, ancestors)
	if err != nil {
		return Approval{}, err
	}
	preVia, preApproved, err := s.preApprovedEpic(ctx, cards, ancestors)
	if err != nil {
		return Approval{}, err
	}
	c := s.Guard.Constitution
	switch {
	case c.Delegates(typ, ancestors, false):
		return Approval{State: ApprovalDelegated, Source: "constitution"}, nil
	case approvedEpic != "" && c.Delegates(typ, ancestors, true):
		return Approval{State: ApprovalEpic, Source: approvedEpic}, nil
	case preApproved && typ != constitution.EpicType:
		return Approval{State: ApprovalPreApproved, Source: preVia}, nil
	case onLine:
		return Approval{State: ApprovalDirect}, nil
	}
	needs := fmt.Sprintf("the king's `approve %s` (channel text, /approve or a %s reaction)", id, approveEmoji)
	if len(ancestors) > 0 {
		needs += ", or approving an ancestor epic when a delegation passes it down"
	}
	return Approval{State: ApprovalProposed, Needs: needs}, nil
}
