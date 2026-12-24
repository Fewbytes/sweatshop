package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/linestore"
	"github.com/Fewbytes/sweatshop/line/station"
)

// fakeStatus serves canned data and records the filters it was asked for.
type fakeStatus struct {
	st     station.Status
	events []linestore.Event
	logs   []linestore.LogLine
	err    error

	eventFilter []string
	logFilter   []string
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

// session runs a Server over pipes and exchanges one request per call.
type session struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Reader
}

func startSession(t *testing.T, src LineSource) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := (&Server{Line: src}).Serve(context.Background(), inR, outW)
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

func TestServerHandshakeListsReadOnlyTools(t *testing.T) {
	s := startSession(t, &fakeStatus{})

	init := s.call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	res := init["result"].(map[string]any)
	if res["protocolVersion"] != protocolVersion {
		t.Fatalf("initialize result = %v", res)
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
	if got := strings.Join(names, ","); got != "line_status,line_events,line_logs" {
		t.Fatalf("tools = %s, want line_status,line_events,line_logs", got)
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
