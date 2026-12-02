package heijunka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
)

// EpicCards reads and closes the line's epics.
type EpicCards interface {
	// EligibleEpics lists the IDs of open epics whose children are all closed
	// (bd epic status: eligible for close).
	EligibleEpics(ctx context.Context) ([]string, error)
	// CloseEpic closes the epic and comments note.
	CloseEpic(ctx context.Context, id, note string) error
}

// EpicCloser closes epics that have nothing left to wait for. Makers never
// work epics, so without it a finished epic stays open for good.
type EpicCloser struct {
	Cards EpicCards
	Log   *log.Logger
}

// Close closes every eligible epic. An epic that fails is logged and left for
// the next wake; the errors are joined and returned after the rest were tried.
func (e EpicCloser) Close(ctx context.Context) error {
	ids, err := e.Cards.EligibleEpics(ctx)
	if err != nil {
		return fmt.Errorf("list eligible epics: %w", err)
	}
	var errs []error
	for _, id := range ids {
		if err := e.Cards.CloseEpic(ctx, id, "heijunka: all children closed; closing the epic"); err != nil {
			errs = append(errs, fmt.Errorf("close epic %s: %w", id, err))
			continue
		}
		if e.Log != nil {
			e.Log.Printf("%s: all children closed; epic closed", id)
		}
	}
	return errors.Join(errs...)
}

// BeadsEpics implements EpicCards with bd run in Dir.
type BeadsEpics struct {
	BeadsNeeds // bd runner
}

// EligibleEpics implements EpicCards. It filters on eligible_for_close itself
// rather than trusting a bd flag to do so.
func (b BeadsEpics) EligibleEpics(ctx context.Context) ([]string, error) {
	out, err := b.bd(ctx, "epic", "status", "--json")
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Epic struct {
			ID string `json:"id"`
		} `json:"epic"`
		EligibleForClose bool `json:"eligible_for_close"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("bd epic status: parse output: %w", err)
	}
	var ids []string
	for _, r := range rows {
		if r.EligibleForClose {
			ids = append(ids, r.Epic.ID)
		}
	}
	return ids, nil
}

// CloseEpic implements EpicCards.
func (b BeadsEpics) CloseEpic(ctx context.Context, id, note string) error {
	if _, err := b.bd(ctx, "comments", "add", "--", id, note); err != nil {
		return err
	}
	_, err := b.bd(ctx, "close", id, "--reason", note)
	return err
}
