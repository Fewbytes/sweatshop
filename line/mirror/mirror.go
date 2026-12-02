// Package mirror publishes a line's refs to the storage mirrors its
// constitution declares (GitHub first). Pushes are fast-forward only. The
// line reads from a mirror only to fast-forward master when the mirror is
// ahead; it reads no other code from one. The push credential is a
// per-line deploy key that lives on the host, outside the line directory.
package mirror

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5/plumbing/transport"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"

	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/gitx"
)

// Credential file names inside a line's mirror credential directory.
const (
	DeployKeyFile  = "deploy_key"
	KnownHostsFile = "known_hosts"
)

// SSHAuth reads the line's deploy key and pinned host keys from credDir. An
// unreadable key or host list is an error: a mirror push never falls back to
// the invoking user's ssh agent or ~/.ssh.
func SSHAuth(credDir string) (transport.AuthMethod, error) {
	auth, err := gitssh.NewPublicKeysFromFile("git", filepath.Join(credDir, DeployKeyFile), "")
	if err != nil {
		return nil, fmt.Errorf("mirror deploy key: %w", err)
	}
	hostKeys, err := gitssh.NewKnownHostsCallback(filepath.Join(credDir, KnownHostsFile))
	if err != nil {
		return nil, fmt.Errorf("mirror known hosts: %w", err)
	}
	auth.HostKeyCallback = hostKeys
	return auth, nil
}

// masterRef is the branch Publish pulls when a mirror is ahead of the line.
const masterRef = "refs/heads/master"

// Publish pushes each of c's storage mirrors the refs it asks for from repo.
// When a push is refused because the mirror is ahead, Publish fast-forwards
// the line's master to the mirror's (gitx.PullFastForward verifies the
// fetched objects first) and pushes once more; it never forces. It tries every
// mirror and returns the joined failures, naming the mirror (never the
// credential).
func Publish(ctx context.Context, repo gitx.Repo, c constitution.Constitution, auth transport.AuthMethod) error {
	var errs []error
	for _, m := range c.StorageMirrors() {
		err := repo.PushFastForward(ctx, m.URL, auth, m.PublishRefs())
		if errors.Is(err, gitx.ErrNotFastForward) {
			if _, pullErr := repo.PullFastForward(ctx, m.URL, auth, masterRef); pullErr != nil {
				err = errors.Join(err, pullErr)
			} else {
				err = repo.PushFastForward(ctx, m.URL, auth, m.PublishRefs())
			}
		}
		if err != nil {
			errs = append(errs, &MirrorError{Mirror: m.Name, Err: err})
		}
	}
	return errors.Join(errs...)
}

// MirrorError is one mirror's publish failure.
type MirrorError struct {
	Mirror string
	Err    error
}

func (e *MirrorError) Error() string { return fmt.Sprintf("mirror %q: %v", e.Mirror, e.Err) }
func (e *MirrorError) Unwrap() error { return e.Err }

// DivergedMirrors names the mirrors whose master diverged from the line's in
// err, an error returned by Publish.
func DivergedMirrors(err error) []string {
	var names []string
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			names = append(names, DivergedMirrors(e)...)
		}
		return names
	}
	var me *MirrorError
	if errors.As(err, &me) && errors.Is(me.Err, gitx.ErrDiverged) {
		names = append(names, me.Mirror)
	}
	return names
}

// WriteDivergenceMetrics writes path, atomically, as Prometheus text with one
// sweatshop_mirror_diverged gauge per storage mirror of c: 1 when err (from
// Publish) says that mirror's master diverged from the line's, else 0. A
// diverged mirror cannot catch up on its own, so vmalert should fire on 1
// rather than leave the failure in a service log.
func WriteDivergenceMetrics(path string, c constitution.Constitution, err error) error {
	diverged := map[string]bool{}
	for _, name := range DivergedMirrors(err) {
		diverged[name] = true
	}
	text := "# TYPE sweatshop_mirror_diverged gauge\n"
	for _, m := range c.StorageMirrors() {
		v := 0
		if diverged[m.Name] {
			v = 1
		}
		text += fmt.Sprintf("sweatshop_mirror_diverged{mirror=%q} %d\n", m.Name, v)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return fmt.Errorf("write divergence metrics: %w", err)
	}
	return os.Rename(tmp, path)
}
