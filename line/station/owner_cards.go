package station

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/linestore"
)

// putOnLine puts card id on the line for an approval whose source is via: it
// ledgers an epic so its descendants inherit, clears the retry blocks an
// approval overrides and adds LabelLine. The king's channel approval and the
// owner's approval share it; each adds its own audit comment.
func putOnLine(ctx context.Context, cards Cards, epics *EpicApprovals, id, via string) error {
	if epics != nil {
		raw, err := cards.Show(ctx, id)
		if err != nil {
			return err
		}
		if typ, _ := cardLineage(raw, id); typ == constitution.EpicType {
			if err := epics.Approve(id, via); err != nil {
				return err
			}
		}
	}
	// A split child inherits its parent's LabelGaveUp, which hides it from
	// every maker; the approval is the retry decision.
	if err := cards.RemoveLabel(ctx, id, LabelGaveUp); err != nil {
		return err
	}
	if err := cards.RemoveLabel(ctx, id, LabelDeferred); err != nil {
		return err
	}
	return cards.AddLabel(ctx, id, LabelLine)
}

// approveAsOwner approves card id for the owner station st. The comment and
// event name the station (never its token), so a laptop approval is auditable
// and distinct from a bare label.
func (s *Server) approveAsOwner(ctx context.Context, cards Cards, st *Station, id string) error {
	via := "owner token " + st.Name
	if err := putOnLine(ctx, cards, s.Epics, id, via); err != nil {
		return err
	}
	if err := cards.Comment(ctx, id, "approved by the owner ("+via+")"); err != nil {
		return err
	}
	s.recordEvent(ctx, st, linestore.EventApprove, id, via)
	return nil
}

// finishOwnerCreate applies what the owner asked of the card out names:
// dependencies, then approval. Labels went in with the create.
func (s *Server) finishOwnerCreate(ctx context.Context, cards Cards, st *Station, out []byte, c NewCard) error {
	var created struct {
		ID string `json:"id"`
	}
	if !unmarshalIssue(out, &created) || validID(created.ID) != nil {
		return fmt.Errorf("created card has no usable id in %q", out)
	}
	for _, blocker := range c.BlockedBy {
		if err := cards.AddDependency(ctx, created.ID, blocker); err != nil {
			return err
		}
	}
	for _, blocked := range c.Blocks {
		if err := cards.AddDependency(ctx, blocked, created.ID); err != nil {
			return err
		}
	}
	if c.Approve {
		return s.approveAsOwner(ctx, cards, st, created.ID)
	}
	return nil
}

// ownerApprove handles POST /v1/cards/{id}/approve.
func (s *Server) ownerApprove(w http.ResponseWriter, r *http.Request, cards Cards, st *Station, id string) (string, error) {
	if err := s.approveAsOwner(r.Context(), cards, st, id); err != nil {
		return "", err
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "approve " + id, nil
}

// ownerDep handles POST /v1/cards/{id}/dep: card id waits on body.blocker.
func (s *Server) ownerDep(w http.ResponseWriter, r *http.Request, cards Cards, st *Station, id string) (string, error) {
	var body struct {
		Blocker string `json:"blocker"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return "", err
	}
	if err := validID(body.Blocker); err != nil {
		return "", err
	}
	if err := cards.AddDependency(r.Context(), id, body.Blocker); err != nil {
		return "", err
	}
	s.recordEvent(r.Context(), st, linestore.EventUpdate, id, "blocked by "+body.Blocker)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "dep " + id, nil
}

// ownerUpdate handles POST /v1/cards/{id}/update: title and priority only.
func (s *Server) ownerUpdate(w http.ResponseWriter, r *http.Request, cards Cards, st *Station, id string) (string, error) {
	var u CardUpdate
	if err := decodeBody(w, r, &u); err != nil {
		return "", err
	}
	if u.Title == nil && u.Priority == nil {
		return "", fail(http.StatusBadRequest, "name a title or priority to update")
	}
	var detail []string
	if u.Title != nil {
		if err := validateTitle(*u.Title); err != nil {
			return "", err
		}
		detail = append(detail, fmt.Sprintf("title %q", *u.Title))
	}
	if u.Priority != nil {
		if err := validatePriority(*u.Priority); err != nil {
			return "", err
		}
		detail = append(detail, fmt.Sprintf("priority %d", *u.Priority))
	}
	if err := cards.Update(r.Context(), id, u); err != nil {
		return "", err
	}
	s.recordEvent(r.Context(), st, linestore.EventUpdate, id, strings.Join(detail, ", "))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "update " + id, nil
}

// ownerClose and ownerReopen handle POST /v1/cards/{id}/close and /reopen for
// the owner, who needs no claim and no constitution delegation.
func (s *Server) ownerClose(w http.ResponseWriter, r *http.Request, cards Cards, st *Station, id string) (string, error) {
	reason, err := s.readReason(w, r)
	if err != nil {
		return "", err
	}
	if err := cards.Close(r.Context(), id, st.AgentID, reason); err != nil {
		return "", err
	}
	if err := s.revokeEpicApproval(id); err != nil {
		return "", err
	}
	s.recordEvent(r.Context(), st, linestore.EventClose, id, reason+" (owner)")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "close " + id, nil
}

func (s *Server) ownerReopen(w http.ResponseWriter, r *http.Request, cards Cards, st *Station, id string) (string, error) {
	reason, err := s.readReason(w, r)
	if err != nil {
		return "", err
	}
	if err := cards.Reopen(r.Context(), id, st.AgentID, reason); err != nil {
		return "", err
	}
	s.recordEvent(r.Context(), st, linestore.EventReopen, id, reason+" (owner)")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return "reopen " + id, nil
}

// readReason decodes a {"reason": ...} body and validates the reason.
func (s *Server) readReason(w http.ResponseWriter, r *http.Request) (string, error) {
	var body struct {
		Reason string `json:"reason"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return "", err
	}
	return body.Reason, requireReason(body.Reason)
}
