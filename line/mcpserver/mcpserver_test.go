package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/station"
)

type fakeStatus struct {
	st  station.Status
	err error
}

func (f fakeStatus) Status(context.Context) (station.Status, error) { return f.st, f.err }

// session runs a Server over pipes and exchanges one request per call.
type session struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Reader
}

func startSession(t *testing.T, src StatusSource) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := (&Server{Status: src}).Serve(context.Background(), inR, outW)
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

func TestServerHandshakeListsLineStatusTool(t *testing.T) {
	s := startSession(t, fakeStatus{})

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
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "line_status" {
		t.Fatalf("tools = %v, want only line_status", tools)
	}
}

func TestLineStatusToolReturnsStationStatus(t *testing.T) {
	s := startSession(t, fakeStatus{st: station.Status{Master: "abc123"}})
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
	s := startSession(t, fakeStatus{err: errors.New("403 forbidden")})
	reply := s.call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"line_status"}}`)
	res := reply["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"]
	if res["isError"] != true || text != "403 forbidden" {
		t.Fatalf("result = %v, want isError with the station's message", res)
	}
}

func TestServerRejectsUnknownToolMethodAndGarbage(t *testing.T) {
	s := startSession(t, fakeStatus{})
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
