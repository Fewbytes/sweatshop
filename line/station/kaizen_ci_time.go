package station

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Fewbytes/sweatshop/line/citime"
)

// KaizenCITimeFiled is the body of POST /v1/kaizen/ci-time/cards: the cards it
// filed, and the causes it skipped because a card for them is still open.
type KaizenCITimeFiled struct {
	Filed   []KaizenCITimeCard `json:"filed"`
	Skipped []KaizenCITimeCard `json:"skipped"`
}

// KaizenCITimeCard names the card of one cause.
type KaizenCITimeCard struct {
	Cause citime.Cause `json:"cause"`
	ID    string       `json:"id"`
}

// ciTimeReport assesses the line's CI time now, against the constitution's
// targets and the window before.
func (s *Server) ciTimeReport(ctx context.Context) (citime.Report, error) {
	if s.Store == nil {
		return citime.Report{}, fail(http.StatusServiceUnavailable, "no run store")
	}
	in := citime.Input{Now: time.Now(), Window: s.Guard.Constitution.CITime.WindowDuration(), Targets: citime.TargetsFrom(s.Guard.Constitution)}
	var err error
	if in.Runs, err = s.Store.Runs(ctx); err != nil {
		return citime.Report{}, err
	}
	if in.Tests, err = s.Store.Tests(ctx); err != nil {
		return citime.Report{}, err
	}
	if in.Checks, err = s.Store.Checks(ctx); err != nil {
		return citime.Report{}, err
	}
	if in.CheckRuns, err = s.Store.CheckRuns(ctx); err != nil {
		return citime.Report{}, err
	}
	return citime.Assess(in), nil
}

// kaizenCITime serves GET /v1/kaizen/ci-time (a citime.Report as JSON).
func (s *Server) kaizenCITime(w http.ResponseWriter, r *http.Request) (string, error) {
	rep, err := s.ciTimeReport(r.Context())
	if err != nil {
		return "", err
	}
	writeJSON(w, http.StatusOK, rep)
	return "kaizen ci-time", nil
}

// fileKaizenCITimeCards serves POST /v1/kaizen/ci-time/cards. It files one card
// per missed cause, labelled citime.Label and citime.CauseLabel, unless a card
// with that cause label is not closed: kaizen has no card-write right of its
// own, so the line files these on its behalf and keeps the dedupe here.
func (s *Server) fileKaizenCITimeCards(w http.ResponseWriter, r *http.Request) (string, error) {
	cards, err := s.cards()
	if err != nil {
		return "", err
	}
	rep, err := s.ciTimeReport(r.Context())
	if err != nil {
		return "", err
	}
	out := KaizenCITimeFiled{Filed: []KaizenCITimeCard{}, Skipped: []KaizenCITimeCard{}}
	for _, d := range rep.Drafts() {
		raw, err := cards.List(r.Context(), ListFilter{Label: citime.CauseLabel(d.Cause)})
		if err != nil {
			return "", err
		}
		var existing []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &existing); err != nil {
			return "", fail(http.StatusBadGateway, "read cards labelled %s: %v", citime.CauseLabel(d.Cause), err)
		}
		open := ""
		for _, c := range existing {
			if c.Status != "closed" {
				open = c.ID
			}
		}
		if open != "" {
			out.Skipped = append(out.Skipped, KaizenCITimeCard{Cause: d.Cause, ID: open})
			continue
		}
		created, err := cards.Create(r.Context(), NewCard{Title: d.Title, Description: d.Description, Type: "task", Priority: 2, Acceptance: d.Acceptance})
		if err != nil {
			return "", err
		}
		var card struct {
			ID string `json:"id"`
		}
		if !unmarshalIssue(created, &card) || card.ID == "" {
			return "", fail(http.StatusBadGateway, "card tracker returned no id for the %s card", d.Cause)
		}
		for _, label := range []string{citime.Label, citime.CauseLabel(d.Cause)} {
			if err := cards.AddLabel(r.Context(), card.ID, label); err != nil {
				return "", err
			}
		}
		out.Filed = append(out.Filed, KaizenCITimeCard{Cause: d.Cause, ID: card.ID})
	}
	writeJSON(w, http.StatusOK, out)
	return "kaizen ci-time cards", nil
}

// KaizenCITime returns the CI-time report of the line.
func (c Client) KaizenCITime(ctx context.Context) (citime.Report, error) {
	var rep citime.Report
	_, err := c.do(ctx, http.MethodGet, "/v1/kaizen/ci-time", nil, nil, &rep)
	return rep, err
}

// FileKaizenCITimeCards files a card for each missed cause that has none open.
func (c Client) FileKaizenCITimeCards(ctx context.Context) (KaizenCITimeFiled, error) {
	var res KaizenCITimeFiled
	_, err := c.do(ctx, http.MethodPost, "/v1/kaizen/ci-time/cards", nil, nil, &res)
	return res, err
}
