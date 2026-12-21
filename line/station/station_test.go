package station

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/Fewbytes/sweatshop/line/cistats"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Fewbytes/sweatshop/line/attest"
	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/gitx/gittest"
	"github.com/Fewbytes/sweatshop/line/guard"
	"github.com/Fewbytes/sweatshop/line/linedir"
	"github.com/Fewbytes/sweatshop/line/linestore"
	"github.com/Fewbytes/sweatshop/line/report"
	"github.com/Fewbytes/sweatshop/line/witness"
)

// ok checks a git call: ok(t)(gittest.Git(...)).
func ok(t *testing.T) func(string, error) {
	return func(_ string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// The check fails, with output, exactly when BROKEN exists.
const checkScript = "test ! -e BROKEN || { echo 'BROKEN is present' >&2; exit 1; }\n"

type rig struct {
	t            *testing.T
	ctx          context.Context
	line         linedir.Line
	srv          *Server
	ts           *httptest.Server
	agent        gitx.Repo
	maker, andon Client
}

// openTestStore opens a line database in a temp directory for a Server built
// by hand rather than by NewFromLine.
func openTestStore(t *testing.T) *linestore.Store {
	t.Helper()
	s, err := linestore.Open(context.Background(), filepath.Join(t.TempDir(), linestore.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ctx := context.Background()
	src := gitx.Repo{Dir: t.TempDir()}
	ok(t)(gittest.Git(ctx, src.Dir, "init", "--quiet", "--initial-branch=master"))
	ok(t)(gittest.Git(ctx, src.Dir, "config", "user.name", "t"))
	ok(t)(gittest.Git(ctx, src.Dir, "config", "user.email", "t@example.com"))
	if err := os.WriteFile(filepath.Join(src.Dir, "check.sh"), []byte(checkScript), 0o644); err != nil {
		t.Fatal(err)
	}
	ok(t)(gittest.Git(ctx, src.Dir, "add", "check.sh"))
	ok(t)(gittest.Git(ctx, src.Dir, "commit", "--quiet", "-m", "seed"))

	l, err := linedir.Init(ctx, linedir.InitOptions{Dir: filepath.Join(t.TempDir(), "line"), Source: src.Dir, Check: "sh check.sh"})
	if err != nil {
		t.Fatal(err)
	}
	// Host-local checks: trust level none, keeping the generated keys and roles.
	c, _, err := constitution.Load(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	c.Trust.Level = "none"
	c.Runner = constitution.Runner{Kind: "local"}
	data, err := toml.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Constitution, data, 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewFromLine(l)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.OpenStore(ctx, l.Dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	agent := gitx.Repo{Dir: filepath.Join(t.TempDir(), "agent")}
	ok(t)(gittest.Git(ctx, src.Dir, "clone", "--quiet", l.Remote, agent.Dir))
	ok(t)(gittest.Git(ctx, agent.Dir, "config", "user.name", "t"))
	ok(t)(gittest.Git(ctx, agent.Dir, "config", "user.email", "t@example.com"))

	r := &rig{t: t, ctx: ctx, line: l, srv: srv, ts: ts, agent: agent}
	r.maker = Client{URL: ts.URL, Token: r.token("maker-1")}
	r.andon = Client{URL: ts.URL, Token: r.token("andon-1")}
	return r
}

func (r *rig) token(name string) string {
	r.t.Helper()
	for _, s := range r.line.Stations {
		if s.Name == name {
			tok, err := s.Token()
			if err != nil {
				r.t.Fatal(err)
			}
			return tok
		}
	}
	r.t.Fatalf("no station %s", name)
	return ""
}

// commit writes (or, with content "", removes) name and commits with msg.
func (r *rig) commit(name, content, msg string) string {
	r.t.Helper()
	full := filepath.Join(r.agent.Dir, name)
	if content == "" {
		if err := os.Remove(full); err != nil {
			r.t.Fatal(err)
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	ok(r.t)(gittest.Git(r.ctx, r.agent.Dir, "add", "-A"))
	ok(r.t)(gittest.Git(r.ctx, r.agent.Dir, "commit", "--quiet", "-m", msg))
	sha, err := r.agent.Commit(r.ctx, "HEAD")
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *rig) master() string {
	r.t.Helper()
	sha, err := (gitx.Repo{Dir: r.line.Remote}).Commit(r.ctx, "refs/heads/master")
	if err != nil {
		r.t.Fatal(err)
	}
	return sha
}

func (r *rig) raw(method, path, token string, body []byte) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.ts.URL+path, bytes.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

func TestUnauthorized(t *testing.T) {
	r := newRig(t)
	for _, tok := range []string{"", "not-a-token", r.token("maker-1") + "x"} {
		for _, route := range [][2]string{{"GET", "/v1/status"}, {"POST", "/v1/attest-line?commit=" + r.master()}, {"GET", "/v1/nope"}} {
			code, body := r.raw(route[0], route[1], tok, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s %s with token %q: %d %s", route[0], route[1], tok, code, body)
			}
			var e struct{ Error string }
			if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error != "unauthorized" {
				t.Fatalf("body = %q", body)
			}
		}
	}
	if _, err := (Client{URL: r.ts.URL, Token: "wrong"}).Status(r.ctx); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("client with wrong token: %v", err)
	}
}

func TestUnclassifiedErrorHidesHostPaths(t *testing.T) {
	r := newRig(t)
	if err := os.RemoveAll(r.line.Remote); err != nil {
		t.Fatal(err)
	}
	code, body := r.raw("GET", "/v1/status", r.token("maker-1"), nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d %s", code, body)
	}
	var e struct{ Error string }
	if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error != "internal error" {
		t.Fatalf("body = %q", body)
	}
}

func TestMergeGoodCommit(t *testing.T) {
	r := newRig(t)
	head := r.commit("src/a.txt", "a", "add a")
	res, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Status != guard.Merged || !res.Attestation.Passed || res.Attestation.Commit != head {
		t.Fatalf("result = %+v", res)
	}
	if got := r.master(); got != head {
		t.Fatalf("master = %s, want %s", got, head)
	}
	st, err := r.maker.Status(r.ctx)
	if err != nil || st.Master != head || st.Event != "" {
		t.Fatalf("status = %+v, %v", st, err)
	}
}

func TestMergeKeepsTheGuardAttestationForSuccession(t *testing.T) {
	r := newRig(t)
	head := r.commit("src/a.txt", "a", "add a")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if ok, why, err := r.srv.guardAttested(head); err != nil || !ok {
		t.Fatalf("guardAttested(%s) = %t %q %v, want the merged commit's attestation kept", head, ok, why, err)
	}
}

func TestMergeOfLandedCommitAnswersMergedWithoutChecks(t *testing.T) {
	r := newRig(t)
	head := r.commit("src/a.txt", "a", "add a")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	before, err := r.maker.PassingRuns(r.ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Status != guard.Merged || res.Guard.Commit != head {
		t.Fatalf("result = %+v, want merged %s", res, head)
	}
	after, err := r.maker.PassingRuns(r.ctx, head)
	if err != nil || len(after) != len(before) {
		t.Fatalf("resubmission ran checks: %d runs, want %d (%v)", len(after), len(before), err)
	}
}

func TestMergeBrokenCommit(t *testing.T) {
	r := newRig(t)
	before := r.master()
	r.commit("BROKEN", "x", "break")
	res, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Attestation.Passed || res.Guard.Status != guard.Rejected || res.Guard.Reason != guard.ReasonChecksFailed {
		t.Fatalf("result = %+v", res)
	}
	if got := r.master(); got != before {
		t.Fatalf("master moved to %s", got)
	}
	checks := res.Attestation.Statement.Predicate.Checks
	if len(checks) != 1 || checks[0].EvidenceID == "" {
		t.Fatalf("checks = %+v", checks)
	}
	// Any station may read any station's evidence.
	log, err := r.andon.Evidence(r.ctx, checks[0].EvidenceID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "BROKEN is present") {
		t.Fatalf("evidence = %q", log)
	}
	if _, err := r.andon.Evidence(r.ctx, "ev_0000000000000000"); err == nil {
		t.Fatal("missing evidence returned no error")
	}
	if code, _ := r.raw("GET", "/v1/evidence/..%2f..%2ftoken", r.token("maker-1"), nil); code == http.StatusOK {
		t.Fatal("served a path outside the evidence directory")
	}
}

// gateRunner holds every check until release is closed.
type gateRunner struct {
	started chan struct{}
	release chan struct{}
}

func (g *gateRunner) Run(ctx context.Context, _, _ string) (witness.RunResult, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return witness.RunResult{}, nil
	case <-ctx.Done():
		return witness.RunResult{}, ctx.Err()
	}
}

func TestOneCheckInFlightPerLine(t *testing.T) {
	r := newRig(t)
	master := r.master()
	gate := &gateRunner{started: make(chan struct{}, 4), release: make(chan struct{})}
	for _, st := range r.srv.Stations {
		if st.Name == "maker-1" {
			st.Witness.Runner = gate
		}
	}
	makerTok := r.token("maker-1")
	first := make(chan int, 1)
	go func() {
		code, _ := r.raw("POST", "/v1/attest-line?commit="+master, makerTok, nil)
		first <- code
	}()
	<-gate.started

	for _, route := range []string{"/v1/attest-line?commit=" + master, "/v1/attest?commit=" + master, "/v1/merge?commit=" + master} {
		code, body := r.raw("POST", route, makerTok, nil)
		var e struct{ Error string }
		if code != http.StatusConflict || json.Unmarshal([]byte(body), &e) != nil || e.Error != "busy" {
			t.Fatalf("%s while busy: %d %s", route, code, body)
		}
	}
	// Other stations share the line's one slot; read-only routes are unaffected.
	var e struct{ Error string }
	if code, body := r.raw("POST", "/v1/attest-line?commit="+master, r.token("andon-1"), nil); code != http.StatusConflict || json.Unmarshal([]byte(body), &e) != nil || e.Error != "busy" {
		t.Fatalf("andon attest-line while maker busy: %d %s", code, body)
	}
	if code, body := r.raw("GET", "/v1/status", makerTok, nil); code != http.StatusOK {
		t.Fatalf("status while busy: %d %s", code, body)
	}

	close(gate.release)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first attest-line = %d", code)
	}
	if code, body := r.raw("POST", "/v1/attest-line?commit="+master, makerTok, nil); code != http.StatusOK {
		t.Fatalf("attest-line after release: %d %s", code, body)
	}
}

func TestAttestOnly(t *testing.T) {
	r := newRig(t)
	before := r.master()
	head := r.commit("src/b.txt", "b", "add b")
	res, err := r.maker.Attest(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed || res.Commit != head || res.Envelope == nil {
		t.Fatalf("result = %+v", res)
	}
	if r.master() != before {
		t.Fatal("attest moved master")
	}
}

func TestBadCommitParam(t *testing.T) {
	r := newRig(t)
	tok := r.token("maker-1")
	for _, path := range []string{
		"/v1/attest?commit=abc123",
		"/v1/merge?commit=HEAD",
		"/v1/attest-line?commit=" + strings.ToUpper(r.master()),
		"/v1/attest-line",
		"/v1/attest?commit=--upload-pack=x",
	} {
		if code, body := r.raw("POST", path, tok, []byte("x")); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if _, err := r.maker.AttestLine(r.ctx, "HEAD"); err == nil {
		t.Error("client AttestLine accepted HEAD")
	}
}

func TestOversizedBundle(t *testing.T) {
	r := newRig(t)
	r.srv.MaxBundle = 1024
	path := "/v1/attest?commit=" + r.master()
	if code, body := r.raw("POST", path, r.token("maker-1"), bytes.Repeat([]byte("x"), 2048)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d %s", code, body)
	}
	// Without a Content-Length the limit is enforced while streaming.
	req, err := http.NewRequest("POST", r.ts.URL+path, io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("x"), 4096))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.token("maker-1"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if req.ContentLength != 0 || resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversized: content-length %d, status %d", req.ContentLength, resp.StatusCode)
	}
	entries, err := os.ReadDir(r.line.Stations[0].StateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".bundle") {
			t.Fatalf("upload left behind: %s", e.Name())
		}
	}
}

func TestBadBundleIs422(t *testing.T) {
	r := newRig(t)
	code, body := r.raw("POST", "/v1/attest?commit="+r.master(), r.token("maker-1"), []byte("not a bundle"))
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, "error") {
		t.Fatalf("garbage bundle: %d %s", code, body)
	}
}

func TestWrongMethodAndUnknownRoute(t *testing.T) {
	r := newRig(t)
	tok := r.token("maker-1")
	if code, _ := r.raw("GET", "/v1/attest?commit="+r.master(), tok, nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET attest: %d", code)
	}
	if code, _ := r.raw("GET", "/v1/nope", tok, nil); code != http.StatusNotFound {
		t.Errorf("unknown route: %d", code)
	}
	if code, _ := r.raw("POST", "/v1/andon/pull", tok, []byte("{not json")); code != http.StatusBadRequest {
		t.Errorf("bad envelope json: %d", code)
	}
}

// landBroken puts a BROKEN commit on master through the guard directly, with
// a passing attestation forged under the maker's (trusted) key.
func (r *rig) landBroken() string {
	r.t.Helper()
	broken := r.commit("BROKEN", "x", "break")
	ok(r.t)(gittest.Git(r.ctx, r.agent.Dir, "push", "--quiet", "origin", broken+":"+guard.CandidatePrefix+broken))
	var maker linedir.Station
	for _, s := range r.line.Stations {
		if s.Name == "maker-1" {
			maker = s
		}
	}
	key, err := attest.LoadPrivateKey(maker.KeyFile)
	if err != nil {
		r.t.Fatal(err)
	}
	tree, err := r.agent.Tree(r.ctx, broken)
	if err != nil {
		r.t.Fatal(err)
	}
	st := attest.NewStatement(broken, tree, attest.ChecksPredicate{
		Role: "maker", AgentID: "maker-1", Constitution: r.srv.Guard.ConstitutionDigest, Runner: "local",
		Checks: []attest.CheckResult{{Name: "ci", Command: "sh check.sh", ExitCode: 0}},
	})
	env, err := attest.SignStatement(key, st)
	if err != nil {
		r.t.Fatal(err)
	}
	res, err := r.srv.Guard.Merge(r.ctx, broken, env)
	if err != nil || res.Status != guard.Merged {
		r.t.Fatalf("forged merge = %+v, %v", res, err)
	}
	ok(r.t)(gittest.Git(r.ctx, r.agent.Dir, "fetch", "--quiet", "origin"))
	return broken
}

func TestAndonFlow(t *testing.T) {
	r := newRig(t)
	broken := r.landBroken()

	failing, err := r.andon.AttestLine(r.ctx, broken)
	if err != nil {
		t.Fatal(err)
	}
	if failing.Passed || failing.Envelope == nil {
		t.Fatalf("attest broken master = %+v", failing)
	}
	pulled, err := r.andon.Pull(r.ctx, *failing.Envelope)
	if err != nil {
		t.Fatal(err)
	}
	if pulled.Status != guard.Stopped || pulled.Event == "" {
		t.Fatalf("pull = %+v", pulled)
	}
	st, err := r.maker.Status(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Event != pulled.Event || st.Andon == nil || st.Andon.Commit != broken || st.Master != broken {
		t.Fatalf("status = %+v", st)
	}

	// An untagged change cannot merge while stopped.
	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "rm", "--quiet", "BROKEN"))
	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "commit", "--quiet", "-m", "untagged fix"))
	res, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Reason != guard.ReasonLineStopped {
		t.Fatalf("untagged merge while stopped = %+v", res)
	}
	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "commit", "--quiet", "--amend", "-m", "fix\n\n"+guard.FixTrailer+": "+pulled.Event))
	fix, err := r.agent.Commit(r.ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Status != guard.Merged || r.master() != fix {
		t.Fatalf("tagged fix = %+v", res)
	}

	passing, err := r.andon.AttestLine(r.ctx, fix)
	if err != nil || !passing.Passed {
		t.Fatalf("attest fixed master = %+v, %v", passing, err)
	}
	cleared, err := r.andon.Clear(r.ctx, *passing.Envelope)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Status != guard.Cleared {
		t.Fatalf("clear = %+v", cleared)
	}
	if st, err := r.andon.Status(r.ctx); err != nil || st.Event != "" || st.Andon != nil {
		t.Fatalf("status after clear = %+v, %v", st, err)
	}
	events, err := r.maker.Events(r.ctx, "", "", "andon-1")
	if err != nil || len(events) != 2 || events[0].Kind != linestore.EventAndonPull || events[1].Kind != linestore.EventAndonClear ||
		!strings.Contains(events[0].Detail, pulled.Event) {
		t.Fatalf("andon events = %+v, %v", events, err)
	}
}

func TestNewFromLineRejectsSharedTokens(t *testing.T) {
	r := newRig(t)
	a, b := r.line.Stations[0], r.line.Stations[1]
	data, err := os.ReadFile(a.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.TokenFile, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFromLine(r.line); err == nil {
		t.Fatal("two stations sharing a token were accepted")
	}
}

func TestRunsStats(t *testing.T) {
	r := newRig(t)
	if code, _ := r.raw("GET", "/v1/runs", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := r.raw("POST", "/v1/runs", r.token("maker-1"), nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", code)
	}
	code, body := r.raw("GET", "/v1/runs", r.token("maker-1"), nil)
	if code != http.StatusOK || !strings.Contains(body, `"runs":[]`) {
		t.Fatalf("empty: %d %s", code, body)
	}
	store := r.srv.Store
	for _, st := range []report.Stats{
		{Commit: "a", Tree: "t1", Role: "maker", DurationMS: 1000, Checks: 2, Failures: 1, Passed: false},
		{Commit: "b", Tree: "t1", Role: "maker", DurationMS: 3000, Checks: 2, Passed: true, ReportKey: "reports/b/junit.xml"},
		{Commit: "c", Tree: "t2", Role: "andon", DurationMS: 2000, Checks: 2, Passed: true},
	} {
		if err := store.RecordRun(r.ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	code, body = r.raw("GET", "/v1/runs?role=maker&limit=1", r.token("andon-1"), nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var resp RunsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Runs) != 1 || resp.Runs[0].Commit != "b" || resp.Runs[0].ReportKey == "" {
		t.Fatalf("runs: %+v", resp.Runs)
	}
	sum := resp.Summary
	if sum.Runs != 2 || sum.Passed != 1 || sum.Failed != 1 || sum.AvgMS != 2000 || sum.MaxMS != 3000 ||
		len(sum.FlakyTrees) != 1 || sum.FlakyTrees[0] != "t1" || sum.Slowest[0].Commit != "b" {
		t.Fatalf("summary: %+v", sum)
	}
	if code, _ := r.raw("GET", "/v1/runs?limit=0", r.token("maker-1"), nil); code != http.StatusBadRequest {
		t.Fatalf("bad limit: %d", code)
	}
}

// Agents may clone the line shallowly; the bundle upload and the
// fetch-and-rebase retry after base_moved must not need the full history.
func TestMergeFromShallowCloneAfterRebase(t *testing.T) {
	r := newRig(t)
	r.commit("src/a.txt", "a", "add a")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}

	shallow := gitx.Repo{Dir: filepath.Join(t.TempDir(), "shallow")}
	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "clone", "--quiet", "--depth", "1", "file://"+r.line.Remote, shallow.Dir))
	ok(t)(gittest.Git(r.ctx, shallow.Dir, "config", "user.name", "t"))
	ok(t)(gittest.Git(r.ctx, shallow.Dir, "config", "user.email", "t@example.com"))

	// master moves on while the shallow clone works.
	r.commit("src/b.txt", "b", "add b")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}

	ok(t)(gittest.Git(r.ctx, shallow.Dir, "checkout", "--quiet", "-b", "work"))
	if err := os.WriteFile(filepath.Join(shallow.Dir, "src", "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok(t)(gittest.Git(r.ctx, shallow.Dir, "add", "-A"))
	ok(t)(gittest.Git(r.ctx, shallow.Dir, "commit", "--quiet", "-m", "add c"))
	res, err := r.maker.Merge(r.ctx, shallow.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Reason != guard.ReasonBaseMoved {
		t.Fatalf("result = %+v, want reason %s", res.Guard, guard.ReasonBaseMoved)
	}

	ok(t)(gittest.Git(r.ctx, shallow.Dir, "fetch", "--quiet", "origin"))
	ok(t)(gittest.Git(r.ctx, shallow.Dir, "rebase", "--quiet", "origin/master"))
	head, err := shallow.Commit(r.ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.maker.Merge(r.ctx, shallow.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Status != guard.Merged || r.master() != head {
		t.Fatalf("result = %+v, master = %s, want %s", res, r.master(), head)
	}
}

func TestStaleBaseSubmitIsRejectedBeforeChecksAndRebasedResubmitMerges(t *testing.T) {
	r := newRig(t)
	seed := r.master()
	r.commit("src/a.txt", "a", "add a")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	landed := r.master()

	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "reset", "--quiet", "--hard", seed))
	// Two commits, and a file that would fail the witness's checks: a rejection
	// by the checks would carry an attestation, a precheck none.
	r.commit("BROKEN", "x", "break")
	stale := r.commit("src/b.txt", "b", "add b")
	res, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !res.StaleBase || res.Guard.Reason != guard.ReasonBaseMoved || res.Guard.Base != landed ||
		!strings.Contains(res.Guard.Detail, landed) || res.Attestation.Envelope != nil || r.master() != landed {
		t.Fatalf("result = %+v, master = %s, want an early base_moved naming %s", res, r.master(), landed)
	}
	events, err := r.andon.Events(r.ctx, "", "", "maker-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[2].Kind != linestore.EventSubmitStaleBase || !strings.Contains(events[2].Detail, stale) {
		t.Fatalf("events = %+v, want the submit and merge of a, then a submit-stale-base", events)
	}

	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "fetch", "--quiet", "origin"))
	ok(t)(gittest.Git(r.ctx, r.agent.Dir, "rebase", "--quiet", "origin/master"))
	r.commit("BROKEN", "", "unbreak")
	head, err := r.agent.Commit(r.ctx, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	res, err = r.maker.Merge(r.ctx, r.agent.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if res.Guard.Status != guard.Merged || r.master() != head {
		t.Fatalf("result = %+v, master = %s, want %s: a branch of several commits on the current base merges as one submit", res, r.master(), head)
	}
}

func TestStatsAndMetricsRoutesServeStoredRunsAndTests(t *testing.T) {
	r := newRig(t)
	if code, _ := r.raw("GET", "/metrics", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("metrics without a token: %d", code)
	}
	now := time.Now()
	if err := r.srv.Store.RecordRun(r.ctx,
		report.Stats{RunID: "r1", Commit: "a", Tree: "t", Role: "maker", StartedAt: now, DurationMS: 4000, Outcome: report.RunFailed}); err != nil {
		t.Fatal(err)
	}
	if err := r.srv.Store.RecordTests(r.ctx, []report.TestRow{
		{RunID: "r1", Commit: "a", Tree: "t", StartedAt: now, Package: "p", Test: "TestBroken", Outcome: report.TestFailed}}); err != nil {
		t.Fatal(err)
	}
	code, body := r.raw("GET", "/v1/stats?since=1d", r.token("maker-1"), nil)
	var sum cistats.Summary
	if code != http.StatusOK || json.Unmarshal([]byte(body), &sum) != nil || sum.Failed != 1 || sum.TestFailureRates[0].Test != "p.TestBroken" {
		t.Fatalf("stats: %d %s", code, body)
	}
	if code, _ := r.raw("GET", "/v1/stats?since=soon", r.token("maker-1"), nil); code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", code)
	}
	code, body = r.raw("GET", "/metrics", r.token("maker-1"), nil)
	if code != http.StatusOK || !strings.Contains(body, `sweatshop_ci_runs_total{outcome="failed"} 1`) ||
		!strings.Contains(body, `sweatshop_ci_test_failure_ratio{test="p.TestBroken"} 1`) {
		t.Fatalf("metrics: %d %s", code, body)
	}
}

func TestCiStatsRouteServesPerCheckDurationAndFlakes(t *testing.T) {
	r := newRig(t)
	if code, _ := r.raw("GET", "/v1/ci/stats", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("ci stats without a token: %d", code)
	}
	now := time.Now()
	if err := r.srv.Store.RecordChecks(r.ctx, []report.CheckRow{
		{RunID: "r1", Commit: "a", StartedAt: now, Check: "test", ExitCode: 1, DurationMS: 4000},
		{RunID: "r2", Commit: "a", StartedAt: now, Check: "test", ExitCode: 0, DurationMS: 6000},
		{RunID: "r2", Commit: "a", StartedAt: now, Check: "lint", ExitCode: 0, DurationMS: 500}}); err != nil {
		t.Fatal(err)
	}
	code, body := r.raw("GET", "/v1/ci/stats?check=test&commit=a&since=1d", r.token("andon-1"), nil)
	var sums []cistats.CheckSummary
	if code != http.StatusOK || json.Unmarshal([]byte(body), &sums) != nil || len(sums) != 1 ||
		sums[0].Runs != 2 || sums[0].Failed != 1 || sums[0].DurationMaxMS != 6000 || !reflect.DeepEqual(sums[0].FlakyCommits, []string{"a"}) {
		t.Fatalf("ci stats: %d %s", code, body)
	}
	if code, _ := r.raw("GET", "/v1/ci/stats?since=soon", r.token("andon-1"), nil); code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", code)
	}
	if code, _ := r.raw("POST", "/v1/ci/stats", r.token("andon-1"), nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", code)
	}
}

func TestEventsRecordSubmitAndMerge(t *testing.T) {
	r := newRig(t)
	head := r.commit("src/a.txt", "a", "add a")
	if _, err := r.maker.Merge(r.ctx, r.agent.Dir, "HEAD"); err != nil {
		t.Fatal(err)
	}
	events, err := r.andon.Events(r.ctx, "", "", "maker-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != linestore.EventSubmit || events[1].Kind != linestore.EventMerge ||
		!strings.Contains(events[0].Detail, head) || events[1].Detail != "commit "+head {
		t.Fatalf("events = %+v", events)
	}
}

func TestCiStatsAndMetricsRoutesSeparateQueueFromRunTimeAndShowRunningAge(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	if err := r.srv.Store.RecordCheckRuns(r.ctx, []report.CheckRunRow{
		{RunID: "r1", Commit: "a", Holder: report.HolderMerge, Check: "ci", QueuedAt: now.Add(-50 * time.Minute), StartedAt: now.Add(-45 * time.Minute),
			FinishedAt: now, Outcome: report.CheckRunTimeout, Stages: []report.Stage{{Name: "test", DurationMS: 2700000}}}}); err != nil {
		t.Fatal(err)
	}
	code, body := r.raw("GET", "/v1/ci/stats?since=1d", r.token("andon-1"), nil)
	var sums []cistats.CheckSummary
	if code != http.StatusOK || json.Unmarshal([]byte(body), &sums) != nil || len(sums) != 1 {
		t.Fatalf("ci stats: %d %s", code, body)
	}
	if s := sums[0]; s.QueueP50MS != 300000 || s.RunP50MS != 2700000 || s.Timeouts != 1 || len(s.Stages) != 1 || s.Stages[0].Stage != "test" {
		t.Fatalf("ci stats = %+v, want 5m queue, 45m run, one timeout, the test stage", s)
	}
	end := r.srv.running.Begin(witness.RunningCheck{Check: "ci", Holder: report.HolderAttest, StartedAt: now.Add(-3 * time.Minute)})
	defer end()
	code, body = r.raw("GET", "/metrics", r.token("maker-1"), nil)
	for _, want := range []string{
		`sweatshop_check_duration_seconds{check="ci",quantile="0.95"} 2700`,
		`sweatshop_check_queue_seconds{check="ci",quantile="0.95"} 300`,
		`sweatshop_check_timeouts_total{check="ci"} 1`,
		`sweatshop_check_running_age_seconds{check="ci",holder="attest"}`,
	} {
		if code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("metrics: %d lack %q:\n%s", code, want, body)
		}
	}
}

func TestCheckWatchWarnsOnceWhenARunningCheckPassesItsWarnAfter(t *testing.T) {
	started := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	srv := &Server{running: &witness.RunningChecks{}}
	srv.running.Begin(witness.RunningCheck{Check: "ci", Commit: "abcdef0123456789", Holder: report.HolderViceroyBootstrap,
		StartedAt: started, Timeout: 45 * time.Minute, WarnAfter: 27 * time.Minute})
	var posts []string
	w := &CheckWatch{Server: srv, Announce: func(_ context.Context, text string) error { posts = append(posts, text); return nil }}
	for _, at := range []time.Duration{20 * time.Minute, 28 * time.Minute, 40 * time.Minute} {
		if err := w.Check(context.Background(), started.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	want := "check ci on abcdef012345 (viceroy_bootstrap) has run 28m0s of its 45m0s timeout"
	if len(posts) != 1 || posts[0] != want {
		t.Fatalf("posts = %q, want exactly %q", posts, want)
	}
}
