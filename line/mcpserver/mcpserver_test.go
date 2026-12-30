package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Fewbytes/sweatshop/line/linestore"
	"github.com/Fewbytes/sweatshop/line/station"
)

// fakeStatus serves canned data and records the filters it was asked for.
type fakeStatus struct {
	st     station.Status
	events []linestore.Event
	logs   []linestore.LogLine
	err    error

	reportKeys []string
	reports    map[string]string
	maxTTL     time.Duration

	eventFilter  []string
	logFilter    []string
	reportPrefix string
	presignKey   string
	presignTTL   time.Duration
}

func (f *fakeStatus) ListReports(_ context.Context, prefix string) ([]string, error) {
	f.reportPrefix = prefix
	return f.reportKeys, f.err
}

func (f *fakeStatus) GetReport(_ context.Context, key string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	body, ok := f.reports[key]
	if !ok {
		return nil, errors.New("404 no object " + key)
	}
	return []byte(body), nil
}

// PresignReport refuses a ttl above maxTTL like the station does.
func (f *fakeStatus) PresignReport(_ context.Context, key string, ttl time.Duration) (station.PresignedReport, error) {
	f.presignKey, f.presignTTL = key, ttl
	if f.err != nil {
		return station.PresignedReport{}, f.err
	}
	if ttl > f.maxTTL {
		return station.PresignedReport{}, errors.New("400 ttl exceeds the constitution's viceroy.presign_max_ttl")
	}
	return station.PresignedReport{URL: "https://bucket/" + key + "?sig=x", TTL: ttl.String()}, nil
}

func (f *fakeStatus) Status(context.Context) (station.Status, error) { return f.st, f.err }

func (f *fakeStatus) Events(_ context.Context, since, card, station string) ([]linestore.Event, error) {
	f.eventFilter = []string{since, card, station}
	return f.events, f.err
}

func (f *fakeStatus) Logs(_ context.Context, since, station string) ([]linestore.LogLine, error) {
	f.logFilter = []string{since, station}
	return f.logs, f.err
}

// fakeLabels applies label changes to one card and refuses any label outside
// its allowlist with the station's 403 text.
type fakeLabels struct {
	allowed map[string]bool
	labels  map[string]bool
}

func (f *fakeLabels) CardLabels(_ context.Context, _ string, change station.LabelChange) error {
	for _, l := range append(append([]string{}, change.Add...), change.Remove...) {
		if !f.allowed[l] {
			return fmt.Errorf("403 label %q is not in the constitution's allowlist", l)
		}
	}
	for _, l := range change.Add {
		f.labels[l] = true
	}
	for _, l := range change.Remove {
		delete(f.labels, l)
	}
	return nil
}

// fakeCards is a card store whose offer can be made to fail:
// offerErr is the 403 a maker token gets.
type fakeCards struct {
	filter   station.ListFilter
	created  station.NewCard
	comments map[string][]string
	closed   map[string]string
	offered  []string
	offerErr error

	approved []string
	updates  map[string]station.CardUpdate
	reopened map[string]string
	blockers map[string]string
	ownerErr error // the 403 a non-owner token gets from the owner actions
}

func (f *fakeCards) CardsList(_ context.Context, filter station.ListFilter) ([]byte, error) {
	f.filter = filter
	return []byte(`[{"id":"x-1"}]`), nil
}

func (f *fakeCards) CardShow(_ context.Context, id string) ([]byte, error) {
	return []byte(`{"id":"` + id + `"}`), nil
}

func (f *fakeCards) CardCreate(_ context.Context, nc station.NewCard) ([]byte, error) {
	f.created = nc
	return []byte(`{"id":"x-2"}`), nil
}

func (f *fakeCards) CardComment(_ context.Context, id, text string) ([]byte, error) {
	f.comments[id] = append(f.comments[id], text)
	return []byte(`{"id":"c-1"}`), nil
}

func (f *fakeCards) CardClose(_ context.Context, id, reason string) error {
	f.closed[id] = reason
	return nil
}

func (f *fakeCards) CardOffer(_ context.Context, id string) ([]byte, error) {
	if f.offerErr != nil {
		return nil, f.offerErr
	}
	f.offered = append(f.offered, id)
	return []byte(`{"offered":"` + id + `"}`), nil
}

func (f *fakeCards) CardApprove(_ context.Context, id string) error {
	if f.ownerErr != nil {
		return f.ownerErr
	}
	f.approved = append(f.approved, id)
	return nil
}

func (f *fakeCards) CardUpdate(_ context.Context, id string, u station.CardUpdate) error {
	if f.ownerErr != nil {
		return f.ownerErr
	}
	f.updates[id] = u
	return nil
}

func (f *fakeCards) CardReopen(_ context.Context, id, reason string) error {
	if f.ownerErr != nil {
		return f.ownerErr
	}
	f.reopened[id] = reason
	return nil
}

func (f *fakeCards) CardDepend(_ context.Context, id, blocker string) error {
	if f.ownerErr != nil {
		return f.ownerErr
	}
	f.blockers[id] = blocker
	return nil
}

func newFakeCards() *fakeCards {
	return &fakeCards{
		comments: map[string][]string{}, closed: map[string]string{},
		updates: map[string]station.CardUpdate{}, reopened: map[string]string{}, blockers: map[string]string{},
	}
}

// toolText calls a tool and returns its isError flag and text.
func (s *session) toolText(name, arguments string) (bool, string) {
	s.t.Helper()
	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + arguments + `}}`)
	res := reply["result"].(map[string]any)
	return res["isError"].(bool), res["content"].([]any)[0].(map[string]any)["text"].(string)
}

// session runs a Server over pipes and exchanges one request per call.
type session struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Reader
}

func startSession(t *testing.T, src LineSource) *session {
	t.Helper()
	return startSessionWith(t, &Server{Line: src})
}

func startSessionWith(t *testing.T, srv *Server) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR, outW)
		outW.Close()
		done <- err
	}()
	t.Cleanup(func() {
		inW.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return &session{t: t, in: inW, out: bufio.NewReader(outR)}
}

func (s *session) send(line string) {
	s.t.Helper()
	if _, err := io.WriteString(s.in, line+"\n"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *session) reply() map[string]any {
	s.t.Helper()
	line, err := s.out.ReadBytes('\n')
	if err != nil {
		s.t.Fatalf("reading reply: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		s.t.Fatalf("reply %q: %v", line, err)
	}
	return m
}

func (s *session) call(line string) map[string]any {
	s.t.Helper()
	s.send(line)
	return s.reply()
}

func TestServerHandshakeListsTools(t *testing.T) {
	s := startSession(t, &fakeStatus{})

	init := s.call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	res := init["result"].(map[string]any)
	if res["protocolVersion"] != protocolVersion {
		t.Fatalf("initialize result = %v", res)
	}
	info, _ := res["serverInfo"].(map[string]any)
	if name, _ := info["name"].(string); name != "sweatshop-line" {
		t.Fatalf("serverInfo.name = %v, want sweatshop-line", info["name"])
	}
	if version, _ := info["version"].(string); version == "" {
		t.Fatalf("serverInfo.version must be a non-empty string, got %v", info["version"])
	}
	if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
		t.Fatalf("initialize does not advertise tools: %v", res)
	}

	// The initialized notification gets no reply, so the next reply must
	// answer tools/list.
	s.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	list := s.call(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := list["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tool := range tools {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	want := "line_status,line_events,line_logs,cards_list,cards_show,cards_create,cards_comment,cards_close,cards_offer,cards_approve,cards_update,cards_reopen,cards_depend,cards_label_add,cards_label_remove,reports_list,reports_get,reports_presign,line_dolt_sync,line_sync_master,constitution_get,constitution_log,constitution_propose"
	if got := strings.Join(names, ","); got != want {
		t.Fatalf("tools = %s, want %s", got, want)
	}
}

func TestLineStatusToolReturnsStationStatus(t *testing.T) {
	s := startSession(t, &fakeStatus{st: station.Status{Master: "abc123"}})
	reply := s.call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"line_status","arguments":{}}}`)
	res := reply["result"].(map[string]any)
	if res["isError"] != false {
		t.Fatalf("result = %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `"abc123"`) {
		t.Fatalf("status text %q lacks master commit abc123", text)
	}
}

func TestLineStatusToolReportsStationErrorVerbatim(t *testing.T) {
	s := startSession(t, &fakeStatus{err: errors.New("403 forbidden")})
	reply := s.call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"line_status"}}`)
	res := reply["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"]
	if res["isError"] != true || text != "403 forbidden" {
		t.Fatalf("result = %v, want isError with the station's message", res)
	}
}

func TestServerRejectsUnknownToolMethodAndGarbage(t *testing.T) {
	s := startSession(t, &fakeStatus{})
	for name, tc := range map[string]struct {
		line string
		code float64
	}{
		"unknown tool":   {`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`, codeMethodNotFound},
		"unknown method": {`{"jsonrpc":"2.0","id":6,"method":"resources/list"}`, codeMethodNotFound},
		"garbage":        {`not json`, codeParseError},
	} {
		got := s.call(tc.line)["error"].(map[string]any)["code"]
		if got != tc.code {
			t.Errorf("%s: error code = %v, want %v", name, got, tc.code)
		}
	}
}

func toolText(t *testing.T, reply map[string]any) string {
	t.Helper()
	res := reply["result"].(map[string]any)
	if res["isError"] != false {
		t.Fatalf("result = %v", res)
	}
	return res["content"].([]any)[0].(map[string]any)["text"].(string)
}

func TestLineEventsToolPassesFiltersAndReturnsEvents(t *testing.T) {
	fake := &fakeStatus{events: []linestore.Event{{Kind: "claim", Card: "c-1", Station: "maker-1"}}}
	s := startSession(t, fake)
	reply := s.call(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"line_events","arguments":{"since":"36h","card":"c-1","station":"maker-1"}}}`)
	text := toolText(t, reply)
	if !strings.Contains(text, `"card":"c-1"`) || !strings.Contains(text, `"kind":"claim"`) {
		t.Fatalf("events text %q lacks the station's event", text)
	}
	if got := strings.Join(fake.eventFilter, "|"); got != "36h|c-1|maker-1" {
		t.Fatalf("event filter since|card|station = %q, want 36h|c-1|maker-1", got)
	}
}

func TestLineLogsToolPassesFiltersAndReturnsLines(t *testing.T) {
	fake := &fakeStatus{logs: []linestore.LogLine{{Source: "serve", Line: "listening"}}}
	s := startSession(t, fake)
	reply := s.call(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"line_logs","arguments":{"since":"7d","station":"serve"}}}`)
	text := toolText(t, reply)
	if !strings.Contains(text, `"line":"listening"`) {
		t.Fatalf("logs text %q lacks the logged line", text)
	}
	if got := strings.Join(fake.logFilter, "|"); got != "7d|serve" {
		t.Fatalf("log filter since|station = %q, want 7d|serve", got)
	}
}

func TestLineLogsToolReportsStationErrorVerbatim(t *testing.T) {
	s := startSession(t, &fakeStatus{err: errors.New("403 viceroy only")})
	reply := s.call(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"line_logs"}}`)
	res := reply["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"]
	if res["isError"] != true || text != "403 viceroy only" {
		t.Fatalf("result = %v, want isError with the station's message", res)
	}
}

func TestLabelToolsAddAndRemoveLabels(t *testing.T) {
	labels := &fakeLabels{allowed: map[string]bool{"needs:king": true}, labels: map[string]bool{}}
	s := startSessionWith(t, &Server{Labels: labels})

	add := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cards_label_add","arguments":{"id":"x-1","label":"needs:king"}}}`)
	if add["result"].(map[string]any)["isError"] != false || !labels.labels["needs:king"] {
		t.Fatalf("after add: reply %v, labels %v", add, labels.labels)
	}
	rm := s.call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cards_label_remove","arguments":{"id":"x-1","label":"needs:king"}}}`)
	if rm["result"].(map[string]any)["isError"] != false || labels.labels["needs:king"] {
		t.Fatalf("after remove: reply %v, labels %v", rm, labels.labels)
	}
}

func TestLabelToolReturnsStationRefusalVerbatim(t *testing.T) {
	labels := &fakeLabels{allowed: map[string]bool{}, labels: map[string]bool{}}
	s := startSessionWith(t, &Server{Labels: labels})

	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cards_label_add","arguments":{"id":"x-1","label":"line"}}}`)
	res := reply["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"]
	want := `403 label "line" is not in the constitution's allowlist`
	if res["isError"] != true || text != want {
		t.Fatalf("result = %v, want isError with %q", res, want)
	}
	if len(labels.labels) != 0 {
		t.Fatalf("refused label was applied: %v", labels.labels)
	}
}

func TestLabelToolRejectsMissingArguments(t *testing.T) {
	s := startSessionWith(t, &Server{Labels: &fakeLabels{}})
	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cards_label_add","arguments":{"id":"x-1"}}}`)
	if got := reply["error"].(map[string]any)["code"]; got != float64(codeInvalidParams) {
		t.Fatalf("error code = %v, want %d", got, codeInvalidParams)
	}
}

func TestReportsToolsListGetAndPresignAcrossReportKinds(t *testing.T) {
	keys := []string{"kaizen/a.json", "heijunka/b.json", "gemba/c.json", "ci/d.txt"}
	fake := &fakeStatus{
		reportKeys: keys,
		reports:    map[string]string{"gemba/c.json": `{"verdict":"ok"}`},
		maxTTL:     time.Hour,
	}
	s := startSession(t, fake)

	list := toolText(t, s.call(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"reports_list","arguments":{"prefix":"k"}}}`))
	var got []string
	if err := json.Unmarshal([]byte(list), &got); err != nil || strings.Join(got, ",") != strings.Join(keys, ",") {
		t.Fatalf("reports_list = %q (%v), want %v", list, err, keys)
	}
	if fake.reportPrefix != "k" {
		t.Fatalf("list prefix = %q, want k", fake.reportPrefix)
	}

	if body := toolText(t, s.call(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"reports_get","arguments":{"key":"gemba/c.json"}}}`)); body != `{"verdict":"ok"}` {
		t.Fatalf("reports_get = %q, want the object bytes", body)
	}

	link := toolText(t, s.call(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"reports_presign","arguments":{"key":"kaizen/a.json","ttl":"15m"}}}`))
	if !strings.Contains(link, `"url":"https://bucket/kaizen/a.json`) || !strings.Contains(link, `"ttl":"15m0s"`) {
		t.Fatalf("reports_presign = %q, want a link living 15m0s", link)
	}
	if fake.presignKey != "kaizen/a.json" || fake.presignTTL != 15*time.Minute {
		t.Fatalf("presign asked for %q ttl %s, want kaizen/a.json 15m", fake.presignKey, fake.presignTTL)
	}
}

func TestReportsPresignRefusesTTLAboveCapAndMalformedTTL(t *testing.T) {
	s := startSession(t, &fakeStatus{maxTTL: time.Hour})
	for name, ttl := range map[string]string{"above cap": "2h", "malformed": "soon"} {
		reply := s.call(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"reports_presign","arguments":{"key":"kaizen/a.json","ttl":"` + ttl + `"}}}`)
		if reply["result"].(map[string]any)["isError"] != true {
			t.Errorf("%s: ttl %s was not refused: %v", name, ttl, reply)
		}
	}
}

func TestReportsGetReportsMissingObjectVerbatim(t *testing.T) {
	s := startSession(t, &fakeStatus{})
	res := s.call(`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"reports_get","arguments":{"key":"nope"}}}`)["result"].(map[string]any)
	if res["isError"] != true || res["content"].([]any)[0].(map[string]any)["text"] != "404 no object nope" {
		t.Fatalf("result = %v, want isError with the station's message", res)
	}
}

// fakeSync stands in for the station's sync routes, including its
// one-Dolt-sync-a-minute limit.
type fakeSync struct {
	doltSynced bool
	repos      []string
}

func (f *fakeSync) DoltSync(context.Context) (station.DoltSyncResult, error) {
	if f.doltSynced {
		return station.DoltSyncResult{}, errors.New("429 dolt sync ran 5s ago; retry in 55s")
	}
	f.doltSynced = true
	return station.DoltSyncResult{Pull: "pulled", Push: "pushed"}, nil
}

func (f *fakeSync) SyncMaster(_ context.Context, repoDir string) (string, error) {
	f.repos = append(f.repos, repoDir)
	return "abc123", nil
}

func toolTextAndError(reply map[string]any) (string, bool) {
	res := reply["result"].(map[string]any)
	return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
}

func TestSyncToolsTriggerDoltAndMasterSync(t *testing.T) {
	sync := &fakeSync{}
	s := startSessionWith(t, &Server{Sync: sync})

	dolt := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"line_dolt_sync","arguments":{}}}`)
	if text, isErr := toolTextAndError(dolt); isErr || text != `{"pull":"pulled","push":"pushed"}` {
		t.Fatalf("line_dolt_sync = %q (isError %v)", text, isErr)
	}
	master := s.call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"line_sync_master","arguments":{"repo":"/clone"}}}`)
	if text, isErr := toolTextAndError(master); isErr || text != `{"master":"abc123"}` || len(sync.repos) != 1 || sync.repos[0] != "/clone" {
		t.Fatalf("line_sync_master = %q (isError %v), repos %v", text, isErr, sync.repos)
	}
}

func TestDoltSyncToolReturnsRateLimitVerbatim(t *testing.T) {
	s := startSessionWith(t, &Server{Sync: &fakeSync{doltSynced: true}})
	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"line_dolt_sync","arguments":{}}}`)
	want := "429 dolt sync ran 5s ago; retry in 55s"
	if text, isErr := toolTextAndError(reply); !isErr || text != want {
		t.Fatalf("result = %q (isError %v), want error %q", text, isErr, want)
	}
}

func TestSyncMasterToolRejectsMissingRepo(t *testing.T) {
	s := startSessionWith(t, &Server{Sync: &fakeSync{}})
	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"line_sync_master","arguments":{}}}`)
	if got := reply["error"].(map[string]any)["code"]; got != float64(codeInvalidParams) {
		t.Fatalf("error code = %v, want %d", got, codeInvalidParams)
	}
}

// fakeConstitution holds a live constitution and the proposals posted for
// approval; propose never touches the live text, as at the station.
type fakeConstitution struct {
	live      string
	proposals []string
}

func (f *fakeConstitution) ConstitutionGet(context.Context) ([]byte, error) {
	return []byte(f.live), nil
}

func (f *fakeConstitution) ConstitutionLog(context.Context) ([]station.ConstitutionEntry, error) {
	return []station.ConstitutionEntry{{Commit: "c2", Message: "raise budget"}, {Commit: "c1", Message: "import"}}, nil
}

func (f *fakeConstitution) ConstitutionPropose(_ context.Context, toml []byte) (int, error) {
	f.proposals = append(f.proposals, string(toml))
	return len(f.proposals), nil
}

func TestConstitutionToolsReadAndOnlyPropose(t *testing.T) {
	fake := &fakeConstitution{live: "name = \"live\"\n"}
	s := startSessionWith(t, &Server{Constitution: fake})

	got := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"constitution_get","arguments":{}}}`)
	if text, isErr := toolTextAndError(got); isErr || text != "name = \"live\"\n" {
		t.Fatalf("constitution_get = %q (isError %v)", text, isErr)
	}
	log := s.call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"constitution_log","arguments":{}}}`)
	wantLog := `[{"commit":"c2","message":"raise budget"},{"commit":"c1","message":"import"}]`
	if text, isErr := toolTextAndError(log); isErr || text != wantLog {
		t.Fatalf("constitution_log = %q (isError %v), want %q", text, isErr, wantLog)
	}
	prop := s.call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"constitution_propose","arguments":{"toml":"name = \"new\"\n"}}}`)
	if text, isErr := toolTextAndError(prop); isErr || text != `{"proposal":1}` {
		t.Fatalf("constitution_propose = %q (isError %v)", text, isErr)
	}
	if len(fake.proposals) != 1 || fake.proposals[0] != "name = \"new\"\n" {
		t.Fatalf("proposals = %q, want the posted TOML", fake.proposals)
	}
	if fake.live != "name = \"live\"\n" {
		t.Fatalf("live constitution = %q, propose must not change it", fake.live)
	}
}

func TestConstitutionProposeToolRejectsMissingToml(t *testing.T) {
	fake := &fakeConstitution{}
	s := startSessionWith(t, &Server{Constitution: fake})
	reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"constitution_propose","arguments":{}}}`)
	if got := reply["error"].(map[string]any)["code"]; got != float64(codeInvalidParams) {
		t.Fatalf("error code = %v, want %d", got, codeInvalidParams)
	}
	if len(fake.proposals) != 0 {
		t.Fatalf("proposals = %q, want none", fake.proposals)
	}
}

func TestCardsToolsReachTheStationAndReturnItsJSON(t *testing.T) {
	cards := newFakeCards()
	s := startSessionWith(t, &Server{Cards: cards})

	for _, tc := range []struct{ tool, args, want string }{
		{"cards_list", `{"status":"open","label":"line","parent":"x-0","ready":true}`, `[{"id":"x-1"}]`},
		{"cards_show", `{"id":"x-1"}`, `{"id":"x-1"}`},
		{"cards_create", `{"title":"T","type":"task","priority":2,"parent":"x-0","labels":["line"],"approve":true}`, `{"id":"x-2"}`},
		{"cards_comment", `{"id":"x-1","text":"hello"}`, `{"id":"c-1"}`},
		{"cards_close", `{"id":"x-1","reason":"done"}`, "ok"},
		{"cards_offer", `{"id":"x-1"}`, `{"offered":"x-1"}`},
	} {
		if isErr, text := s.toolText(tc.tool, tc.args); isErr || text != tc.want {
			t.Errorf("%s = (isError %v, %q), want %q", tc.tool, isErr, text, tc.want)
		}
	}

	if want := (station.ListFilter{Status: "open", Label: "line", Parent: "x-0", Ready: true}); cards.filter != want {
		t.Errorf("list filter = %+v, want %+v", cards.filter, want)
	}
	nc := cards.created
	if nc.Title != "T" || nc.Type != "task" || nc.Priority != 2 || nc.Parent != "x-0" || len(nc.Labels) != 1 || !nc.Approve {
		t.Errorf("created = %+v", nc)
	}
	if got := cards.comments["x-1"]; len(got) != 1 || got[0] != "hello" {
		t.Errorf("comments = %v", got)
	}
	if cards.closed["x-1"] != "done" || len(cards.offered) != 1 {
		t.Errorf("closed = %v, offered = %v", cards.closed, cards.offered)
	}
}

func TestCardsOfferReturnsStation403Verbatim(t *testing.T) {
	cards := newFakeCards()
	cards.offerErr = errors.New("403 offer is not for makers")
	s := startSessionWith(t, &Server{Cards: cards})

	isErr, text := s.toolText("cards_offer", `{"id":"x-1"}`)
	if !isErr || text != "403 offer is not for makers" {
		t.Fatalf("cards_offer = (isError %v, %q), want the station's 403", isErr, text)
	}
}

func TestCardsOwnerToolsReachTheStation(t *testing.T) {
	cards := newFakeCards()
	s := startSessionWith(t, &Server{Cards: cards})

	for _, tc := range []struct{ tool, args string }{
		{"cards_approve", `{"id":"x-1"}`},
		{"cards_update", `{"id":"x-1","title":"New","priority":0}`},
		{"cards_reopen", `{"id":"x-1","reason":"regressed"}`},
		{"cards_depend", `{"id":"x-1","blocker":"x-0"}`},
	} {
		if isErr, text := s.toolText(tc.tool, tc.args); isErr || text != "ok" {
			t.Errorf("%s = (isError %v, %q), want ok", tc.tool, isErr, text)
		}
	}

	if len(cards.approved) != 1 || cards.approved[0] != "x-1" {
		t.Errorf("approved = %v", cards.approved)
	}
	u := cards.updates["x-1"]
	if u.Title == nil || *u.Title != "New" || u.Priority == nil || *u.Priority != 0 {
		t.Errorf("update = %+v, want title New and priority 0", u)
	}
	if cards.reopened["x-1"] != "regressed" || cards.blockers["x-1"] != "x-0" {
		t.Errorf("reopened = %v, blockers = %v", cards.reopened, cards.blockers)
	}
}

func TestCardsUpdateLeavesOmittedFieldsNil(t *testing.T) {
	cards := newFakeCards()
	s := startSessionWith(t, &Server{Cards: cards})
	s.toolText("cards_update", `{"id":"x-1","priority":3}`)
	if u := cards.updates["x-1"]; u.Title != nil || u.Priority == nil || *u.Priority != 3 {
		t.Fatalf("update = %+v, want only priority 3", u)
	}
}

func TestCardsOwnerToolsReturnStation403Verbatim(t *testing.T) {
	cards := newFakeCards()
	cards.ownerErr = errors.New("403 owner only")
	s := startSessionWith(t, &Server{Cards: cards})
	for tool, args := range map[string]string{
		"cards_approve": `{"id":"x-1"}`,
		"cards_update":  `{"id":"x-1","title":"T"}`,
		"cards_reopen":  `{"id":"x-1","reason":"r"}`,
		"cards_depend":  `{"id":"x-1","blocker":"x-0"}`,
	} {
		if isErr, text := s.toolText(tool, args); !isErr || text != "403 owner only" {
			t.Errorf("%s = (isError %v, %q), want the station's 403", tool, isErr, text)
		}
	}
}

func TestCardsToolsRejectMissingArguments(t *testing.T) {
	s := startSessionWith(t, &Server{Cards: newFakeCards()})
	for tool, args := range map[string]string{
		"cards_show":    `{}`,
		"cards_offer":   `{}`,
		"cards_close":   `{}`,
		"cards_comment": `{"id":"x-1"}`,
		"cards_create":  `{"title":"T"}`,
		"cards_approve": `{}`,
		"cards_update":  `{"id":"x-1"}`,
		"cards_reopen":  `{}`,
		"cards_depend":  `{"id":"x-1"}`,
	} {
		reply := s.call(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`)
		if got := reply["error"].(map[string]any)["code"]; got != float64(codeInvalidParams) {
			t.Errorf("%s error code = %v, want %d", tool, got, codeInvalidParams)
		}
	}
}
