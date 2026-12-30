package station

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Fewbytes/sweatshop/line/cistats"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/attest"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/guard"
	"github.com/Fewbytes/sweatshop/line/witness"
)

// Client talks to the station API from inside a station container.
type Client struct {
	URL   string // e.g. http://host.containers.internal:7468
	Token string
	Gen   string       // viceroy generation, sent as X-Sweatshop-Gen
	HTTP  *http.Client // nil → default with 3h timeout (checks are slow)
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 3 * time.Hour}
}

// Busy-retry policy: the line runs one check at a time and answers 409 busy
// while another is in flight.
var (
	busyInitial = 5 * time.Second
	busyMax     = 60 * time.Second
	busyGiveUp  = 30 * time.Minute
)

// do sends a request, retrying 409 busy with capped backoff, and returns the
// result of the last attempt.
func (c Client) do(ctx context.Context, method, path string, query url.Values, body io.Reader, out any) ([]byte, error) {
	deadline := time.Now().Add(busyGiveUp)
	wait := busyInitial
	for {
		data, busy, err := c.doOnce(ctx, method, path, query, body, out)
		if !busy {
			return data, err
		}
		if time.Now().Add(wait).After(deadline) {
			return nil, fmt.Errorf("%w (gave up waiting after %s)", err, busyGiveUp)
		}
		seeker, ok := body.(io.Seeker)
		if body != nil && !ok {
			return nil, err
		}
		if ok {
			if _, serr := seeker.Seek(0, io.SeekStart); serr != nil {
				return nil, err
			}
		}
		fmt.Fprintf(os.Stderr, "station %s %s: line busy, retrying in %s\n", method, path, wait)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		wait = min(wait*2, busyMax)
	}
}

// doOnce is one attempt; busy reports a 409 {"error":"busy"} response. It
// decodes a 2xx JSON body into out (or returns the raw body when out is nil). Non-2xx responses become errors carrying the
// server's message.
// APIError is a non-2xx answer from the station that carried an error body.
// Callers branch on Code with errors.As (a refused claim is 409).
type APIError struct {
	Method, Path, Status, Msg string
	Code                      int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("station %s %s: %s: %s", e.Method, e.Path, e.Status, e.Msg)
}

func (c Client) doOnce(ctx context.Context, method, path string, query url.Values, body io.Reader, out any) (_ []byte, busy bool, _ error) {
	u := strings.TrimRight(c.URL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	if f, ok := body.(*os.File); ok {
		body = io.NopCloser(f) // the transport must not close a body we may resend
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if c.Gen != "" {
		req.Header.Set(GenHeader, c.Gen)
	}
	resp, data, err := c.roundTrip(req)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		busy, err := statusError(method, path, resp, data)
		return nil, busy, err
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, false, fmt.Errorf("station %s %s: decode response: %w", method, path, err)
		}
	}
	return data, false, nil
}

// roundTrip sends req and reads the whole response body; resp.Body is already
// closed, so use resp only for its status.
func (c Client) roundTrip(req *http.Request) (resp *http.Response, data []byte, err error) {
	resp, err = c.http().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, data, nil
}

// statusError turns a non-2xx response into an error carrying the server's
// message; busy reports a 409 {"error":"busy"} response.
func statusError(method, path string, resp *http.Response, data []byte) (busy bool, _ error) {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil && e.Error != "" {
		return resp.StatusCode == http.StatusConflict && e.Error == "busy", &APIError{Method: method, Path: path, Code: resp.StatusCode, Status: resp.Status, Msg: e.Error}
	}
	return false, fmt.Errorf("station %s %s: %s", method, path, resp.Status)
}

// bundle resolves rev in repoDir and writes a bundle carrying exactly one ref
// under refs/sweatshop/ (the witness's contract), excluding what the line
// already has. The caller must call cleanup. It needs only the history down to
// origin/master, so a shallow clone works
// (TestMergeFromShallowCloneAfterRebase).
func bundle(ctx context.Context, repoDir, rev string) (commit, path string, cleanup func(), err error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", "", nil, fmt.Errorf("invalid revision %q", rev)
	}
	repo := gitx.Repo{Dir: repoDir}
	if commit, err = repo.Commit(ctx, rev); err != nil {
		return "", "", nil, fmt.Errorf("resolve %s: %w", rev, err)
	}
	dir, err := os.MkdirTemp("", "sweatshop-bundle-")
	if err != nil {
		return "", "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "candidate.bundle")
	const base = "refs/remotes/origin/master"
	baseCommit := ""
	if exists, err := repo.RefExists(ctx, base); err != nil {
		cleanup()
		return "", "", nil, err
	} else if exists {
		if baseCommit, err = repo.Commit(ctx, base); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	if err := repo.CreateBundle(ctx, path, "refs/sweatshop/candidate", commit, baseCommit); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("bundle %s (is it already on origin/master?): %w", rev, err)
	}
	return commit, path, cleanup, nil
}

func (c Client) postBundle(ctx context.Context, path, repoDir, rev string, out any) error {
	commit, file, cleanup, err := bundle(ctx, repoDir, rev)
	if err != nil {
		return err
	}
	defer cleanup()
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = c.do(ctx, http.MethodPost, path, url.Values{"commit": {commit}}, f, out)
	return err
}

// Attest asks the station's witness to run the required checks on rev.
func (c Client) Attest(ctx context.Context, repoDir, rev string) (witness.AttestResult, error) {
	var res witness.AttestResult
	err := c.postBundle(ctx, "/v1/attest", repoDir, rev, &res)
	return res, err
}

// Merge attests rev and, if it passes, submits it to the merge guard.
func (c Client) Merge(ctx context.Context, repoDir, rev string) (witness.MergeResult, error) {
	var res witness.MergeResult
	err := c.postBundle(ctx, "/v1/merge", repoDir, rev, &res)
	return res, err
}

// AttestLine attests a commit already on the line (the andon watcher's call).
func (c Client) AttestLine(ctx context.Context, commit string) (witness.AttestResult, error) {
	var res witness.AttestResult
	_, err := c.do(ctx, http.MethodPost, "/v1/attest-line", url.Values{"commit": {commit}}, nil, &res)
	return res, err
}

func (c Client) andon(ctx context.Context, path string, env attest.Envelope) (guard.Result, error) {
	body, err := json.Marshal(env)
	if err != nil {
		return guard.Result{}, err
	}
	var res guard.Result
	_, err = c.do(ctx, http.MethodPost, path, nil, bytes.NewReader(body), &res)
	return res, err
}

// Pull stops the line on a signed failing attestation of the current master.
func (c Client) Pull(ctx context.Context, env attest.Envelope) (guard.Result, error) {
	return c.andon(ctx, "/v1/andon/pull", env)
}

// Clear restarts the line on a signed passing attestation of the current master.
func (c Client) Clear(ctx context.Context, env attest.Envelope) (guard.Result, error) {
	return c.andon(ctx, "/v1/andon/clear", env)
}

// PassingRuns returns the stored runs of commit that passed, newest first.
func (c Client) PassingRuns(ctx context.Context, commit string) ([]RunInfo, error) {
	var res RunsResponse
	_, err := c.do(ctx, http.MethodGet, "/v1/runs", url.Values{"commit": {commit}, "passed": {"true"}}, nil, &res)
	return res.Runs, err
}

// Stats returns the CI statistics of the runs since the given --since value
// ("" for all history).
func (c Client) Stats(ctx context.Context, since string) (cistats.Summary, error) {
	var sum cistats.Summary
	_, err := c.do(ctx, http.MethodGet, "/v1/stats", url.Values{"since": {since}}, nil, &sum)
	return sum, err
}

// CheckStats returns the per-check CI statistics; empty since, check and
// commit match everything.
func (c Client) CheckStats(ctx context.Context, since, check, commit string) ([]cistats.CheckSummary, error) {
	var sums []cistats.CheckSummary
	_, err := c.do(ctx, http.MethodGet, "/v1/ci/stats", url.Values{"since": {since}, "check": {check}, "commit": {commit}}, nil, &sums)
	return sums, err
}

func (c Client) Status(ctx context.Context) (Status, error) {
	var st Status
	_, err := c.do(ctx, http.MethodGet, "/v1/status", nil, nil, &st)
	return st, err
}

// Heartbeat tells the line this station is alive and what it is doing.
func (c Client) Heartbeat(ctx context.Context, hb Heartbeat) error {
	now := time.Now()
	hb.Clock = &now
	_, err := c.postJSON(ctx, "/v1/stations/heartbeat", hb)
	return err
}

// Evidence returns the check log recorded under id.
func (c Client) Evidence(ctx context.Context, id string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/evidence/"+url.PathEscape(id), nil, nil, nil)
}

// CardsList lists cards as the host's bd reports them (JSON).
func (c Client) CardsList(ctx context.Context, f ListFilter) ([]byte, error) {
	q := url.Values{}
	for k, v := range map[string]string{"status": f.Status, "label": f.Label, "parent": f.Parent} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if f.Ready {
		q.Set("ready", "true")
	}
	return c.do(ctx, http.MethodGet, "/v1/cards", q, nil, nil)
}

func (c Client) CardShow(ctx context.Context, id string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/cards/"+url.PathEscape(id), nil, nil, nil)
}

func (c Client) postJSON(ctx context.Context, path string, v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, path, nil, bytes.NewReader(body), nil)
}

// postJSONForKey posts v and returns the "key" of the {"key": ...} response
// (the object-store key the line stored the payload under).
func (c Client) postJSONForKey(ctx context.Context, path string, v any) (string, error) {
	out, err := c.postJSON(ctx, path, v)
	if err != nil {
		return "", err
	}
	var res struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", err
	}
	return res.Key, nil
}

// CardCreate creates a card (viceroy; the owner may also set labels,
// dependencies and approval).
func (c Client) CardCreate(ctx context.Context, nc NewCard) ([]byte, error) {
	return c.postJSON(ctx, "/v1/cards", nc)
}

// CardComment adds a comment (viceroy on any card, other roles on their own).
func (c Client) CardComment(ctx context.Context, id, text string) ([]byte, error) {
	return c.postJSON(ctx, "/v1/cards/"+url.PathEscape(id)+"/comments", map[string]string{"text": text})
}

// CardNeeds labels the caller's own card needs:<role> (king or a station
// role), blocking it on that role.
func (c Client) CardNeeds(ctx context.Context, id, role string) error {
	return c.cardAction(ctx, id, "needs", map[string]string{"role": role})
}

func (c Client) cardAction(ctx context.Context, id, action string, body any) error {
	_, err := c.postJSON(ctx, "/v1/cards/"+url.PathEscape(id)+"/"+action, body)
	return err
}

// CardClaim claims the card for the calling station's agent (maker only).
func (c Client) CardClaim(ctx context.Context, id string) error {
	return c.cardAction(ctx, id, "claim", struct{}{})
}

// CardClose closes a card the station holds (maker), or any card (owner).
func (c Client) CardClose(ctx context.Context, id, reason string) error {
	return c.cardAction(ctx, id, "close", map[string]string{"reason": reason})
}

// CardRelease reopens a card the station holds, recording reason (maker only).
func (c Client) CardRelease(ctx context.Context, id, reason string) error {
	return c.cardAction(ctx, id, "release", map[string]string{"reason": reason})
}

// CardGiveUp comments reason on a card the station holds and labels it
// LabelGaveUp, and needs:king when escalateToKing (maker only). The station
// rejects a blank reason.
func (c Client) CardGiveUp(ctx context.Context, id, reason string, escalateToKing bool) error {
	return c.cardAction(ctx, id, "give-up", struct {
		Reason         string `json:"reason"`
		EscalateToKing bool   `json:"escalate_to_king"`
	}{reason, escalateToKing})
}

// CardResolve closes a card the station holds because its work is already
// done (maker only). commit is the master commit that did it; empty is
// accepted only for a card labelled LabelResolvedNoop.
func (c Client) CardResolve(ctx context.Context, id, commit, reason string) error {
	return c.cardAction(ctx, id, "resolve", struct {
		Commit string `json:"commit,omitempty"`
		Reason string `json:"reason"`
	}{commit, reason})
}

// CardUpdate changes a card's title or priority (owner only).
func (c Client) CardUpdate(ctx context.Context, id string, u CardUpdate) error {
	return c.cardAction(ctx, id, "update", u)
}

// CardReopen reopens a closed card, recording reason (owner only).
func (c Client) CardReopen(ctx context.Context, id, reason string) error {
	return c.cardAction(ctx, id, "reopen", map[string]string{"reason": reason})
}

// CardApprove puts a card on the line, recording the owner token's station
// as the source (owner only).
func (c Client) CardApprove(ctx context.Context, id string) error {
	return c.cardAction(ctx, id, "approve", struct{}{})
}

// MemoryRemember stores or replaces the project memory key (owner only).
func (c Client) MemoryRemember(ctx context.Context, key, insight string) error {
	_, err := c.postJSON(ctx, "/v1/memories", MemoryNote{Key: key, Insight: insight})
	return err
}

// Memories lists the project memories as JSON, narrowed to search when it is
// not empty (owner only).
func (c Client) Memories(ctx context.Context, search string) ([]byte, error) {
	q := url.Values{}
	if search != "" {
		q.Set("search", search)
	}
	return c.do(ctx, http.MethodGet, "/v1/memories", q, nil, nil)
}

// MemoryForget deletes the project memory key (owner only).
func (c Client) MemoryForget(ctx context.Context, key string) error {
	_, err := c.postJSON(ctx, "/v1/memories/"+url.PathEscape(key)+"/forget", struct{}{})
	return err
}

// CardDepend makes card id wait on blocker (owner only).
func (c Client) CardDepend(ctx context.Context, id, blocker string) error {
	return c.cardAction(ctx, id, "dep", map[string]string{"blocker": blocker})
}

// CardOffer labels the card for the line or proposes it (viceroy and owner).
func (c Client) CardOffer(ctx context.Context, id string) ([]byte, error) {
	return c.do(ctx, http.MethodPost, "/v1/cards/"+url.PathEscape(id)+"/offer", nil, nil, nil)
}

// CardLabels adds and removes labels on a card (viceroy, within the
// constitution's label list; owner, any label).
func (c Client) CardLabels(ctx context.Context, id string, change LabelChange) error {
	return c.cardAction(ctx, id, "labels", change)
}

// ChannelInbox returns the channel messages after the given ID as JSON,
// waiting up to wait for one (viceroy only).
func (c Client) ChannelInbox(ctx context.Context, after string, wait time.Duration) ([]byte, error) {
	q := url.Values{}
	if after != "" {
		q.Set("after", after)
	}
	if wait > 0 {
		q.Set("wait", wait.String())
	}
	return c.do(ctx, http.MethodGet, "/v1/channel/inbox", q, nil, nil)
}

// ChannelPost posts one message of at most 1900 characters (viceroy only).
//
// from names whose message is being relayed ("" for the viceroy's own words);
// the station appends the speaker footer.
func (c Client) ChannelPost(ctx context.Context, text, from string) error {
	_, err := c.postJSON(ctx, "/v1/channel/post", map[string]string{"text": text, "from": from})
	return err
}

// ChannelTyping shows the bot as typing in the channel for about ten seconds
// (viceroy only).
func (c Client) ChannelTyping(ctx context.Context) error {
	_, err := c.postJSON(ctx, "/v1/channel/typing", struct{}{})
	return err
}

// TestamentGet returns the viceroy's latest testament; ok is false when none
// has been stored.
func (c Client) TestamentGet(ctx context.Context) (body []byte, ok bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/v1/testament", nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, data, err := c.roundTrip(req)
	if err != nil {
		return nil, false, err
	}
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return nil, false, nil
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		_, err := statusError(http.MethodGet, "/v1/testament", resp, data)
		return nil, false, err
	}
	return data, true, nil
}

// TestamentPut stores a new testament version (viceroy only).
func (c Client) TestamentPut(ctx context.Context, body []byte) error {
	_, err := c.do(ctx, http.MethodPut, "/v1/testament", nil, bytes.NewReader(body), nil)
	return err
}

// ConstitutionGet returns the current constitution TOML.
func (c Client) ConstitutionGet(ctx context.Context) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/v1/constitution", nil, nil, nil)
}

// ConstitutionEntry is one commit in the constitution's history.
type ConstitutionEntry struct {
	Commit  string `json:"commit"`
	Message string `json:"message"`
}

// ConstitutionLog lists the constitution's history, newest first.
func (c Client) ConstitutionLog(ctx context.Context) ([]ConstitutionEntry, error) {
	var out struct {
		Entries []ConstitutionEntry `json:"entries"`
	}
	_, err := c.do(ctx, http.MethodGet, "/v1/constitution/log", nil, nil, &out)
	return out.Entries, err
}

// ConstitutionPropose submits a full new constitution for the king's approval
// (viceroy only) and returns the proposal number.
func (c Client) ConstitutionPropose(ctx context.Context, toml []byte) (int, error) {
	var out struct {
		Proposal int `json:"proposal"`
	}
	_, err := c.do(ctx, http.MethodPost, "/v1/constitution/proposals", nil, bytes.NewReader(toml), &out)
	return out.Proposal, err
}

// ViceroySucceed asks the line to start a new viceroy generation at commit
// (viceroy only).
func (c Client) ViceroySucceed(ctx context.Context, commit string) ([]byte, error) {
	return c.do(ctx, http.MethodPost, "/v1/viceroy/succeed", url.Values{"commit": {commit}}, nil, nil)
}

// ViceroyCheckin reports that this generation is up (viceroy only).
func (c Client) ViceroyCheckin(ctx context.Context) ([]byte, error) {
	return c.do(ctx, http.MethodPost, "/v1/viceroy/checkin", nil, nil, nil)
}

// DeployRequest asks the line to redeploy itself to commit, which the king
// must then approve (viceroy only).
func (c Client) DeployRequest(ctx context.Context, commit string) ([]byte, error) {
	return c.do(ctx, http.MethodPost, "/v1/deploy/requests", url.Values{"commit": {commit}}, nil, nil)
}

// DeployNotice tells the line a same-host trigger (hook or timer) saw master
// move; the line deploys only an attested master and answers whether the
// commit is new (deployer token only).
func (c Client) DeployNotice(ctx context.Context, trigger string) ([]byte, error) {
	return c.do(ctx, http.MethodPost, "/v1/deploy/notices", url.Values{"trigger": {trigger}}, nil, nil)
}

// WorkloadRequest asks the line for a workload; the policy decides, and the
// king may be asked. A denied request returns an error carrying the reason.
func (c Client) WorkloadRequest(ctx context.Context, spec WorkloadSpec) (Workload, error) {
	body, err := json.Marshal(spec)
	if err != nil {
		return Workload{}, err
	}
	var out Workload
	_, err = c.do(ctx, http.MethodPost, "/v1/workloads", nil, bytes.NewReader(body), &out)
	return out, err
}

// WorkloadGet returns workload id, which must be the caller's own (gemba: any).
func (c Client) WorkloadGet(ctx context.Context, id string) (Workload, error) {
	var out Workload
	_, err := c.do(ctx, http.MethodGet, "/v1/workloads/"+url.PathEscape(id), nil, nil, &out)
	return out, err
}

// WorkloadList returns the caller's workloads (gemba: all).
func (c Client) WorkloadList(ctx context.Context) ([]Workload, error) {
	var out []Workload
	_, err := c.do(ctx, http.MethodGet, "/v1/workloads", nil, nil, &out)
	return out, err
}

// WorkloadStop stops workload id, or withdraws it if the king has not approved it.
func (c Client) WorkloadStop(ctx context.Context, id string) (Workload, error) {
	var out Workload
	_, err := c.do(ctx, http.MethodDelete, "/v1/workloads/"+url.PathEscape(id), nil, nil, &out)
	return out, err
}

// WorkloadLogs returns the latest log tail the controller reported for id.
func (c Client) WorkloadLogs(ctx context.Context, id string) (string, error) {
	b, err := c.do(ctx, http.MethodGet, "/v1/workloads/"+url.PathEscape(id)+"/logs", nil, nil, nil)
	return string(b), err
}

// ControllerPending returns the workloads the controller must act on. Only
// the controller's token may call it.
func (c Client) ControllerPending(ctx context.Context) ([]Workload, error) {
	var out []Workload
	_, err := c.do(ctx, http.MethodGet, "/v1/controller/pending", nil, nil, &out)
	return out, err
}

// ControllerReport records the state the controller observed for a workload.
func (c Client) ControllerReport(ctx context.Context, rep WorkloadStatus) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, "/v1/controller/status", nil, bytes.NewReader(body), nil)
	return err
}
