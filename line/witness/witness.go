// Package witness attests commits: it runs the constitution's required checks
// on a clean checkout it owns and signs the result.
//
// In the M1 deployment the witness runs on the host inside `sweatshop line
// serve`, and the agent runs in a container that reaches it over the station
// API. Candidates arrive as git bundles (AttestBundle); the agent's repository
// and config are never read. Agent commands are not witnessed: trust rests on
// this package's clean-room check run.
//
// ExecRunner and Attest(sourceDir) run checks in the caller's uid and read a
// local directory; they are the trust-none development path (agentshd), where a
// malicious agent can read the key and alter witness state.
package witness

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Fewbytes/sweatshop/line/attest"
	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/report"
)

type Witness struct {
	Key                ed25519.PrivateKey
	Role               string
	AgentID            string
	Constitution       constitution.Constitution
	ConstitutionDigest string
	Runner             Runner
	// CacheDir is a witness-owned bare repository. The agent's repository is
	// only ever read in process, for its refs and objects: no git program
	// runs against it and its config and hooks are never consulted.
	CacheDir string
	// CheckoutDir is where each run's checkout is created; "" means the
	// system temp directory. A container runner bind-mounts the checkout
	// through the host engine, so when the witness itself runs in a container
	// this must be a path that exists at the same location on the host.
	CheckoutDir string
	// Upstream is the path of the line's bare remote. It is trusted and the
	// witness only reads it, except to push candidates in MergeBundle.
	Upstream string
	Now      func() time.Time
	// Reporter, when set, publishes each completed run's JUnit/HTML reports
	// and records its duration and statistics. Failures are logged only: they
	// never change the verdict.
	Reporter *report.Reporter
	// Cold runs the checks with empty Go caches and network module lookups,
	// under the constitution's cold_timeout, to prove the line builds from
	// nothing. The signed predicate is the same as for a warm run.
	Cold bool
	// Running, when set, tracks the checks this witness is executing; the
	// station shares one across its witnesses.
	Running *RunningChecks

	mu    sync.Mutex
	swept bool
}

type AttestResult struct {
	Commit    string           `json:"commit"`
	Passed    bool             `json:"passed"`
	Statement attest.Statement `json:"statement"`
	Envelope  *attest.Envelope `json:"envelope,omitempty"`
}

func (w *Witness) Attest(ctx context.Context, sourceDir, rev string) (AttestResult, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return AttestResult{}, fmt.Errorf("invalid revision %q", rev)
	}
	return w.attest(ctx, func(ctx context.Context, cache gitx.Repo) (string, error) {
		return w.fetch(ctx, cache, sourceDir, rev)
	})
}

var fullHex = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func checkFullHex(commit string) error {
	if !fullHex.MatchString(commit) {
		return fmt.Errorf("commit %q is not a full lowercase hex object id", commit)
	}
	return nil
}

// seed refreshes the cache's view of the line from the trusted upstream.
func (w *Witness) seed(ctx context.Context, cache gitx.Repo) error {
	if w.Upstream == "" {
		return errors.New("witness has no upstream")
	}
	if err := cache.Fetch(ctx, gitx.Repo{Dir: w.Upstream}, true, "+refs/heads/*:"+lineHeadsPrefix+"*"); err != nil {
		return fmt.Errorf("seed from upstream: %w", err)
	}
	return nil
}

// AttestBundle attests commit, which must arrive in the git bundle at
// bundlePath. The agent's repository is never read: the bundle is verified
// against the line's own history and fetched into a nonce-named namespace.
func (w *Witness) AttestBundle(ctx context.Context, bundlePath, commit string) (AttestResult, error) {
	return w.attestBundle(ctx, bundlePath, commit, nil)
}

// attestBundle is AttestBundle with an optional admit hook run on the fetched
// commit before any check; its error aborts the attestation.
func (w *Witness) attestBundle(ctx context.Context, bundlePath, commit string, admit func(context.Context, gitx.Repo, string) error) (AttestResult, error) {
	if err := checkFullHex(commit); err != nil {
		return AttestResult{}, err
	}
	return w.attest(ctx, func(ctx context.Context, cache gitx.Repo) (string, error) {
		if err := w.seed(ctx, cache); err != nil {
			return "", err
		}
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		prefix := "refs/bundle/" + hex.EncodeToString(raw) + "/"
		defer w.deleteRefs(ctx, cache, prefix)
		if err := cache.FetchBundle(ctx, bundlePath, lineHeadsPrefix, false, "+refs/sweatshop/*:"+prefix+"*"); err != nil {
			return "", fmt.Errorf("fetch bundle: %w", err)
		}
		got, err := cache.Commit(ctx, commit)
		if err != nil || got != commit {
			return "", fmt.Errorf("%s is not in the bundle", commit)
		}
		in, err := cache.ReachableFromRefs(ctx, commit, prefix)
		if err != nil {
			return "", err
		}
		if !in {
			return "", fmt.Errorf("%s is not reachable from the bundle's ref", commit)
		}
		if admit != nil {
			if err := admit(ctx, cache, commit); err != nil {
				return "", err
			}
		}
		return commit, nil
	})
}

// AttestLine attests a commit already on the line, without any bundle. The
// Andon watcher uses it to attest master.
func (w *Witness) AttestLine(ctx context.Context, commit string) (AttestResult, error) {
	if err := checkFullHex(commit); err != nil {
		return AttestResult{}, err
	}
	return w.attest(ctx, func(ctx context.Context, cache gitx.Repo) (string, error) {
		if err := w.seed(ctx, cache); err != nil {
			return "", err
		}
		got, err := cache.Commit(ctx, commit)
		if err != nil || got != commit {
			return "", fmt.Errorf("%s is not on the line", commit)
		}
		in, err := cache.ReachableFromRefs(ctx, commit, lineHeadsPrefix)
		if err != nil {
			return "", err
		}
		if !in {
			return "", fmt.Errorf("%s is not reachable from the line's branches", commit)
		}
		return commit, nil
	})
}

// sweepStaleRefs removes per-attestation refs left behind by an earlier
// process that died before its deferred cleanup ran. It runs once per Witness,
// under w.mu, before this process creates any such ref.
func (w *Witness) sweepStaleRefs(ctx context.Context, cache gitx.Repo) {
	if w.swept {
		return
	}
	w.swept = true
	w.deleteRefs(ctx, cache, "refs/bundle/")
	w.deleteRefs(ctx, cache, "refs/witness/")
}

func (w *Witness) deleteRefs(ctx context.Context, cache gitx.Repo, prefix string) {
	ctx = context.WithoutCancel(ctx)
	refs, err := cache.RefNames(ctx, prefix)
	if err != nil {
		return
	}
	for _, ref := range refs {
		_ = cache.DeleteRef(ctx, ref)
	}
}

// attest fetches via fetch, checks out the commit it returns, and runs and
// signs the required checks.
func (w *Witness) attest(ctx context.Context, fetch func(context.Context, gitx.Repo) (string, error)) (AttestResult, error) {
	if len(w.Constitution.Checks.Required) == 0 {
		return AttestResult{}, errors.New("constitution has no required checks; refusing to attest")
	}
	commit, tree, checkout, docsOnly, cleanup, err := w.prepare(ctx, fetch)
	if err != nil {
		return AttestResult{}, err
	}
	defer cleanup()
	return w.run(ctx, commit, tree, checkout, docsOnly)
}

// unreferencedGrace is how long an object no ref reaches stays in the cache,
// so an attestation in flight never loses objects it has just stored.
const unreferencedGrace = 14 * 24 * time.Hour

// lineHeadsPrefix is where seed mirrors the upstream's branches in the cache.
const lineHeadsPrefix = "refs/line/heads/"

var errCheckTimeout = errors.New("check timed out")

// checkEnv is prepended to every check command. It rides on the command
// because the check definition (`just ci`) is the candidate's and gated; the
// signed predicate keeps the constitution's command unchanged.
//   - -json makes every `go test` emit the JSON events that
//     report.ParseGoTestJSON reads; commands that do not accept it ignore it.
//     Other runners print JUnit XML, which report.ParseJUnitXML reads.
//   - -mod=readonly keeps a check from editing go.mod or go.sum.
//
// The Go, pnpm and deno caches are an optimisation only: an empty volume is a normal state,
// so GOPROXY stays at its default and the run downloads and fills the volume.
//   - SWEATSHOP_STAGE_TIMINGS names the file where the check may write its
//     stage timings (report.StageTimingsFile).
const checkEnv = `export GOFLAGS="${GOFLAGS:+$GOFLAGS }-json -mod=readonly" SWEATSHOP_STAGE_TIMINGS="$PWD/` + report.StageTimingsFile + `"; `

// coldCheckEnv replaces checkEnv in a cold run: fresh throwaway caches, so the
// volumes stay untouched.
const coldCheckEnv = checkEnv + `export GOMODCACHE="$(mktemp -d)" GOCACHE="$(mktemp -d)" npm_config_store_dir="$(mktemp -d)" DENO_DIR="$(mktemp -d)"; `

// run executes the required checks in checkout and signs the outcome. For a
// docsOnly commit, checks marked skip_for_docs_only are recorded as skipped
// instead of run.
func (w *Witness) run(ctx context.Context, commit, tree, checkout string, docsOnly bool) (AttestResult, error) {
	predicate := attest.ChecksPredicate{
		Role: w.Role, AgentID: w.AgentID,
		Constitution: w.ConstitutionDigest, Runner: w.Constitution.Runner.ID(),
	}
	passed := true
	started := w.now()
	req, ok := ctx.Value(requestKey{}).(Request)
	if !ok {
		req = Request{Holder: report.HolderUnattributed, QueuedAt: started}
	}
	var timings []report.Check
	timeout, prefix := w.Constitution.Checks.TimeoutDuration(), checkEnv
	if w.Cold {
		timeout, prefix = w.Constitution.Checks.ColdTimeoutDuration(), coldCheckEnv
	}
	for _, check := range w.Constitution.Checks.Required {
		if docsOnly && check.SkipForDocsOnly {
			predicate.Checks = append(predicate.Checks, attest.CheckResult{
				Name: check.Name, Command: check.Command, Skipped: attest.SkippedDocsOnly,
			})
			continue
		}
		checkCtx, cancel := context.WithTimeoutCause(ctx, timeout, errCheckTimeout)
		checkStart := w.now()
		clearStageTimings(checkout)
		endRunning := w.Running.Begin(RunningCheck{
			Check: check.Name, Commit: commit, Holder: req.Holder, StartedAt: checkStart,
			Timeout: timeout, WarnAfter: w.Constitution.Checks.WarnAfterDuration(timeout),
		})
		run, err := w.Runner.Run(checkCtx, checkout, prefix+check.Command)
		endRunning()
		checkEnd := w.now()
		elapsed := checkEnd.Sub(checkStart)
		cut := checkCtx.Err() != nil
		timedOut := cut && ctx.Err() == nil
		cancel()
		// A check that timed out or was cancelled is a runner error, never a
		// signed failure: otherwise starving a check would let an agent mint
		// signed evidence that master fails (and pull the cord at will). The
		// run is still reported, as infra, so it shows in the CI metrics
		// without counting against any test.
		switch {
		case timedOut:
			err = fmt.Errorf("run check %s: timed out after %s", check.Name, timeout)
		case cut:
			err = fmt.Errorf("run check %s: %w", check.Name, ctx.Err())
		case err != nil:
			err = fmt.Errorf("run check %s: %w", check.Name, err)
		}
		if err != nil {
			w.publish(ctx, report.Run{
				Commit: commit, Tree: tree, Role: w.Role, AgentID: w.AgentID, Runner: predicate.Runner,
				QueuedAt: req.QueuedAt, Holder: req.Holder,
				StartedAt: started, FinishedAt: w.now().UTC(), Checks: timings, Infra: err.Error(),
				Cut: &report.CutCheck{Name: check.Name, StartedAt: checkStart, FinishedAt: checkEnd, TimedOut: timedOut},
			})
			return AttestResult{}, err
		}
		predicate.Checks = append(predicate.Checks, attest.CheckResult{
			Name: check.Name, Command: check.Command, ExitCode: run.ExitCode, EvidenceID: run.EvidenceID,
		})
		timings = append(timings, report.Check{
			Name: check.Name, Command: check.Command, ExitCode: run.ExitCode,
			Duration: elapsed, EvidenceID: run.EvidenceID, Tests: report.ParseTestOutput(run.Output),
			StartedAt: checkStart, FinishedAt: checkEnd, Stages: readStages(checkout, check.Name, elapsed),
		})
		if run.ExitCode != 0 {
			passed = false
			break
		}
	}
	predicate.FinishedAt = w.now().UTC()

	statement := attest.NewStatement(commit, tree, predicate)
	// Failing runs are signed too: andon needs signed evidence of failure. The
	// guard rejects a failing attestation for merge, so this widens nothing.
	env, err := attest.SignStatement(w.Key, statement)
	if err != nil {
		return AttestResult{}, err
	}
	w.publish(ctx, report.Run{
		Commit: commit, Tree: tree, Role: w.Role, AgentID: w.AgentID, Runner: predicate.Runner,
		QueuedAt: req.QueuedAt, Holder: req.Holder,
		StartedAt: started, FinishedAt: predicate.FinishedAt, Checks: timings,
	})
	return AttestResult{Commit: commit, Passed: passed, Statement: statement, Envelope: &env}, nil
}

func (w *Witness) publish(ctx context.Context, run report.Run) {
	if w.Reporter == nil {
		return
	}
	if err := w.Reporter.Publish(context.WithoutCancel(ctx), run); err != nil {
		log.Printf("witness: report %s: %v", run.Commit, err)
	}
}

// prepare serializes access to the shared cache: fetch, resolve, and check
// out under the lock; checks themselves run outside it.
func (w *Witness) prepare(ctx context.Context, fetch func(context.Context, gitx.Repo) (string, error)) (commit, tree, checkout string, docsOnly bool, cleanup func(), err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	cache, err := w.cache(ctx)
	if err != nil {
		return "", "", "", false, nil, err
	}
	w.sweepStaleRefs(ctx, cache)
	// Rejected candidates and finished attestations leave unreferenced
	// objects; prune them once they pass the grace period.
	if err = cache.PruneUnreachable(ctx, unreferencedGrace); err != nil {
		return "", "", "", false, nil, err
	}
	if commit, err = fetch(ctx, cache); err != nil {
		return "", "", "", false, nil, err
	}
	if tree, err = cache.Tree(ctx, commit); err != nil {
		return "", "", "", false, nil, err
	}
	paths, hasParent, err := cache.FirstParentChange(ctx, commit)
	if err != nil {
		return "", "", "", false, nil, err
	}
	docsOnly = hasParent && w.Constitution.Checks.DocsOnly(paths)
	if checkout, cleanup, err = w.checkout(ctx, cache, commit); err != nil {
		return "", "", "", false, nil, err
	}
	return commit, tree, checkout, docsOnly, cleanup, nil
}

func (w *Witness) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Witness) cache(ctx context.Context) (gitx.Repo, error) {
	repo := gitx.Repo{Dir: w.CacheDir}
	if _, err := os.Stat(filepath.Join(w.CacheDir, "HEAD")); err == nil {
		return repo, nil
	}
	if err := os.MkdirAll(w.CacheDir, 0o700); err != nil {
		return repo, err
	}
	return repo, repo.Init(ctx, true)
}

func (w *Witness) fetch(ctx context.Context, cache gitx.Repo, sourceDir, rev string) (string, error) {
	err := cache.Fetch(ctx, gitx.Repo{Dir: sourceDir}, true, "+HEAD:refs/source/HEAD", "+refs/heads/*:refs/source/heads/*")
	if err != nil {
		return "", fmt.Errorf("fetch from %s: %w", sourceDir, err)
	}
	for _, candidate := range []string{"refs/source/" + rev, "refs/source/heads/" + rev, rev} {
		commit, err := cache.Commit(ctx, candidate)
		if err != nil {
			continue
		}
		in, err := cache.ReachableFromRefs(ctx, commit, "refs/source/")
		if err != nil {
			return "", err
		}
		if in {
			return commit, nil
		}
	}
	return "", errors.New(rev + " is not reachable from the agent's branches")
}

// checkout produces a self-contained repository at commit, so it also works
// when mounted into a container where the cache path does not exist.
func (w *Witness) checkout(ctx context.Context, cache gitx.Repo, commit string) (string, func(), error) {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return "", nil, err
	}
	ref := "refs/witness/" + commit + "/" + hex.EncodeToString(nonce)
	if err := cache.SetRef(ctx, ref, commit); err != nil {
		return "", nil, err
	}
	if w.CheckoutDir != "" {
		if err := os.MkdirAll(w.CheckoutDir, 0o755); err != nil {
			return "", nil, err
		}
	}
	dir, err := os.MkdirTemp(w.CheckoutDir, "witness-checkout-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() {
		// Files a container created under another uid (rootful podman on
		// Linux) can make this fail for a non-root witness; say so rather
		// than leak the checkout silently.
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("witness: remove checkout %s: %v", dir, err)
		}
		_ = cache.DeleteRef(context.WithoutCancel(ctx), ref)
	}
	if err := (gitx.Repo{Dir: dir}).CheckoutDetached(ctx, cache, commit); err != nil {
		cleanup()
		return "", nil, err
	}
	if err := makeCheckoutWorldWritable(dir); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

// makeCheckoutWorldWritable lets any uid read and write the checkout. A
// container runner bind-mounts it at /src and runs the check as the image's
// unprivileged user with every capability dropped; where the container shares
// the host's uids (rootful podman on Linux) that user cannot enter a
// root-owned 0700 directory. Docker Desktop and the podman machine on macOS
// remap ownership, which is why this only shows on Linux. The checkout is
// disposable and private to this attestation.
func makeCheckoutWorldWritable(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		perm := info.Mode().Perm() | 0o666
		if d.IsDir() || info.Mode().Perm()&0o111 != 0 {
			perm |= 0o111
		}
		return os.Chmod(path, perm)
	})
}
