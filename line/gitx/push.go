package gitx

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// ErrNotFastForward means a push was refused because the remote's ref is not
// an ancestor of the one pushed.
var ErrNotFastForward = errors.New("remote ref is not an ancestor of the pushed ref")

// PushFastForward pushes the refs matching patterns (full ref names or
// patterns with one *, e.g. refs/tags/*) to the repository at url. It never
// forces: a ref that is not a descendant of the remote's value is an error,
// and refs already up to date are not. auth may be nil for a local path.
func (r Repo) PushFastForward(ctx context.Context, url string, auth transport.AuthMethod, patterns []string) error {
	repo, err := r.open(ctx)
	if err != nil {
		return err
	}
	specs := make([]config.RefSpec, len(patterns))
	for i, p := range patterns {
		specs[i] = config.RefSpec(p + ":" + p)
	}
	// Repository.PushContext would look up a configured remote and ignore
	// RemoteURL, so push through a throwaway Remote.
	remote := git.NewRemote(repo.Storer, &config.RemoteConfig{Name: "mirror", URLs: []string{url}})
	err = remote.PushContext(ctx, &git.PushOptions{RemoteName: "mirror", RefSpecs: specs, Auth: auth})
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	// go-git reports the refusal, local or from the server, as plain text.
	if err != nil && strings.Contains(err.Error(), "non-fast-forward") {
		return fmt.Errorf("push to %s: %w: %w", url, ErrNotFastForward, err)
	}
	if err != nil {
		return fmt.Errorf("push to %s: %w", url, err)
	}
	return nil
}

// mirrorFetchRef holds the remote's value of a ref while PullFastForward
// checks it; it is deleted before PullFastForward returns.
const mirrorFetchRef = "refs/mirror-fetch/head"

// ErrDiverged means the remote's ref and the local one each hold commits the
// other lacks, so neither can fast-forward to the other.
var ErrDiverged = errors.New("local and remote refs have diverged")

// PullFastForward fetches ref from the repository at url and, when the remote
// holds a descendant of the local ref, moves the local ref to it. It reports
// whether the ref moved. A remote value that is the local value or its
// ancestor changes nothing. A remote value that is neither a descendant nor
// an ancestor returns ErrDiverged: resolving that needs a human or a rebase,
// and this never rewrites local history. The fetched commit's objects are
// verified with VerifyClosure before the ref moves.
func (r Repo) PullFastForward(ctx context.Context, url string, auth transport.AuthMethod, ref string) (bool, error) {
	repo, err := r.open(ctx)
	if err != nil {
		return false, err
	}
	remote := git.NewRemote(repo.Storer, &config.RemoteConfig{Name: "mirror", URLs: []string{url}})
	err = remote.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "mirror",
		RefSpecs:   []config.RefSpec{config.RefSpec("+" + ref + ":" + mirrorFetchRef)},
		Auth:       auth,
		Tags:       git.NoTags,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return false, fmt.Errorf("fetch %s from %s: %w", ref, url, err)
	}
	defer repo.Storer.RemoveReference(plumbing.ReferenceName(mirrorFetchRef))
	remoteValue, err := r.Ref(ctx, mirrorFetchRef)
	if err != nil {
		return false, err
	}
	local, err := r.Ref(ctx, ref)
	if err != nil {
		return false, err
	}
	behind, err := r.IsAncestor(ctx, remoteValue, local)
	if err != nil {
		return false, err
	}
	if behind {
		return false, nil
	}
	ahead, err := r.IsAncestor(ctx, local, remoteValue)
	if err != nil {
		return false, err
	}
	if !ahead {
		return false, fmt.Errorf("%s at %s is %s, local is %s: %w", ref, url, remoteValue, local, ErrDiverged)
	}
	if err := r.VerifyClosure(ctx, remoteValue, local); err != nil {
		return false, fmt.Errorf("fetched %s from %s is incomplete: %w", ref, url, err)
	}
	if err := r.UpdateRef(ctx, ref, remoteValue, local); err != nil {
		return false, err
	}
	return true, nil
}
