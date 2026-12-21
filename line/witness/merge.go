package witness

import (
	"context"
	"errors"
	"fmt"

	"github.com/Fewbytes/sweatshop/line/attest"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/guard"
)

// Merger is the merge guard as the witness sees it.
type Merger interface {
	Merge(ctx context.Context, commit string, env attest.Envelope) (guard.Result, error)
	// CurrentBase is the commit a candidate must build on to merge now.
	CurrentBase(ctx context.Context) (string, error)
}

// MergeResult is the outcome of a submission. StaleBase marks a rejection
// made before any check ran, as opposed to one the guard made after them.
type MergeResult struct {
	Attestation AttestResult `json:"attestation"`
	Guard       guard.Result `json:"guard"`
	StaleBase   bool         `json:"stale_base,omitempty"`
}

// staleBaseError means a bundled candidate does not build on the line's current base.
type staleBaseError struct{ base string }

func (e *staleBaseError) Error() string {
	return "the candidate is not based on the current master " + e.base + "; rebase and retry"
}

// Merge attests rev and, only if every check passed, pushes it to remote as a
// candidate and asks the guard to merge it.
func (w *Witness) Merge(ctx context.Context, sourceDir, rev, remote string, merger Merger) (MergeResult, error) {
	attestation, err := w.Attest(ctx, sourceDir, rev)
	if err != nil {
		return MergeResult{}, err
	}
	return w.pushAndMerge(ctx, attestation, remote, merger)
}

// MergeBundle is Merge for a candidate delivered as a git bundle; the
// candidate is pushed to the witness's upstream.
//
// A candidate that does not build on the guard's current base is rejected as
// base_moved before any check runs: a rejection after a long run wastes it.
func (w *Witness) MergeBundle(ctx context.Context, bundlePath, commit string, merger Merger) (MergeResult, error) {
	attestation, err := w.attestBundle(ctx, bundlePath, commit, func(ctx context.Context, cache gitx.Repo, commit string) error {
		base, err := merger.CurrentBase(ctx)
		if err != nil {
			return err
		}
		// A base the cache lacks was pushed after the cache was seeded.
		if _, err := cache.Commit(ctx, base); err != nil {
			return &staleBaseError{base}
		}
		based, err := cache.IsAncestor(ctx, base, commit)
		if err != nil {
			return err
		}
		if !based {
			return &staleBaseError{base}
		}
		return nil
	})
	var stale *staleBaseError
	if errors.As(err, &stale) {
		return MergeResult{
			Guard: guard.Result{
				Status: guard.Rejected, Reason: guard.ReasonBaseMoved, Commit: commit, Base: stale.base,
				Detail: stale.Error() + "; nothing was checked",
			},
			StaleBase: true,
		}, nil
	}
	if err != nil {
		return MergeResult{}, err
	}
	return w.pushAndMerge(ctx, attestation, w.Upstream, merger)
}

func (w *Witness) pushAndMerge(ctx context.Context, attestation AttestResult, remote string, merger Merger) (MergeResult, error) {
	result := MergeResult{Attestation: attestation}
	if !attestation.Passed {
		result.Guard = guard.Result{
			Status: guard.Rejected, Reason: guard.ReasonChecksFailed, Commit: attestation.Commit,
			Detail: "witness checks failed; nothing was submitted",
		}
		return result, nil
	}
	cache := gitx.Repo{Dir: w.CacheDir}
	if err := cache.PushCommit(ctx, gitx.Repo{Dir: remote}, attestation.Commit, guard.CandidatePrefix+attestation.Commit); err != nil {
		return result, fmt.Errorf("push candidate: %w", err)
	}
	var err error
	result.Guard, err = merger.Merge(ctx, attestation.Commit, *attestation.Envelope)
	return result, err
}
