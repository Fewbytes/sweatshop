package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/cardsclient"
	"github.com/Fewbytes/sweatshop/line/gitx/gittest"
)

// ownerDesk is an owner's machine: a project checkout whose origin is
// github.com/Org/proj, and a lines.toml whose line "proj" serves it from a
// fake station that records what the owner sent.
type ownerDesk struct {
	env      cardsEnv
	requests []string // "METHOD path token body"
}

func newOwnerDesk(t *testing.T, lineURL func(station *httptest.Server) string) *ownerDesk {
	t.Helper()
	d := &ownerDesk{}
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.requests = append(d.requests, r.Method+" "+r.URL.RequestURI()+" "+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" "+string(body))
		w.Write([]byte(`{"id":"proj-1"}`))
	}))
	t.Cleanup(station.Close)

	checkout := t.TempDir()
	ctx := context.Background()
	for _, args := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", "git@github.com:Org/proj.git"}} {
		if _, err := gittest.Git(ctx, checkout, args...); err != nil {
			t.Fatal(err)
		}
	}
	cfg := filepath.Join(t.TempDir(), "lines.toml")
	toml := "[lines.proj]\nrepo = \"github.com/Org/proj\"\nurl = \"" + lineURL(station) + "\"\ntoken = \"keychain:proj-owner\"\n"
	if err := os.WriteFile(cfg, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	d.env = cardsEnv{Dir: checkout, ConfigPath: cfg, Keychain: func(_ context.Context, item string) (string, error) {
		return "token-of-" + item, nil
	}}
	return d
}

func (d *ownerDesk) cards(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := cardsCommand(args, strings.NewReader(stdin), &out, d.env)
	return out.String(), err
}

func TestCardsCreateFilesOnTheCheckoutsLineWithoutNamingIt(t *testing.T) {
	d := newOwnerDesk(t, func(s *httptest.Server) string { return s.URL })
	out, err := d.cards(t, "why it matters\n", "create", "--title", "T", "--type", "task", "--label", "scope:docs", "--blocked-by", "proj-0", "--approve")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != `{"id":"proj-1"}` || len(d.requests) != 1 {
		t.Fatalf("out %q, requests %q", out, d.requests)
	}
	method, rest, _ := strings.Cut(d.requests[0], " ")
	path, rest, _ := strings.Cut(rest, " ")
	token, body, _ := strings.Cut(rest, " ")
	if method != "POST" || path != "/v1/cards" || token != "token-of-proj-owner" {
		t.Errorf("request %q", d.requests[0])
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got["title"] != "T" || got["description"] != "why it matters" || got["approve"] != true || got["blocked_by"].([]any)[0] != "proj-0" {
		t.Errorf("body %s", body)
	}
}

func TestCardsForAnUnknownRepoNamesLinesToml(t *testing.T) {
	d := newOwnerDesk(t, func(s *httptest.Server) string { return s.URL })
	if _, err := gittest.Git(context.Background(), d.env.Dir, "remote", "set-url", "origin", "git@github.com:Org/stranger.git"); err != nil {
		t.Fatal(err)
	}
	_, err := d.cards(t, "", "list")
	if err == nil || !strings.Contains(err.Error(), d.env.ConfigPath) {
		t.Fatalf("want an error naming %s, got %v", d.env.ConfigPath, err)
	}
	if len(d.requests) != 0 {
		t.Errorf("nothing may reach a line: %q", d.requests)
	}
	if _, err := d.cards(t, "", "--line", "proj", "list"); err != nil {
		t.Errorf("--line must pick the line regardless of the remotes: %v", err)
	}
}

func TestCardsSubcommandsReachTheirStationRoutes(t *testing.T) {
	d := newOwnerDesk(t, func(s *httptest.Server) string { return s.URL })
	for _, c := range []struct {
		stdin string
		args  []string
		want  string
	}{
		{"", []string{"show", "proj-5"}, "GET /v1/cards/proj-5 "},
		{"", []string{"list", "--status", "open", "--label", "line"}, "GET /v1/cards?label=line&status=open "},
		{"", []string{"ready"}, "GET /v1/cards?ready=true "},
		{"hi\n", []string{"comment", "proj-5"}, `POST /v1/cards/proj-5/comments token-of-proj-owner {"text":"hi"}`},
		{"", []string{"label", "proj-5", "--add", "a", "--remove", "b"}, `POST /v1/cards/proj-5/labels token-of-proj-owner {"add":["a"],"remove":["b"]}`},
		{"", []string{"update", "proj-5", "--priority", "0"}, `POST /v1/cards/proj-5/update token-of-proj-owner {"priority":0}`},
		{"done\n", []string{"close", "proj-5"}, `POST /v1/cards/proj-5/close token-of-proj-owner {"reason":"done"}`},
		{"again\n", []string{"reopen", "proj-5"}, `POST /v1/cards/proj-5/reopen token-of-proj-owner {"reason":"again"}`},
		{"", []string{"approve", "proj-5"}, `POST /v1/cards/proj-5/approve token-of-proj-owner {}`},
		{"", []string{"dep", "proj-5", "--on", "proj-4"}, `POST /v1/cards/proj-5/dep token-of-proj-owner {"blocker":"proj-4"}`},
	} {
		d.requests = nil
		if _, err := d.cards(t, c.stdin, c.args...); err != nil {
			t.Errorf("cards %v: %v", c.args, err)
			continue
		}
		if len(d.requests) != 1 || !strings.Contains(d.requests[0], c.want) {
			t.Errorf("cards %v sent %q, want it to contain %q", c.args, d.requests, c.want)
		}
	}
}

func TestCardsSSHLineURLOpensATunnel(t *testing.T) {
	d := newOwnerDesk(t, func(s *httptest.Server) string {
		return "ssh://owner@line.example/" + strings.TrimPrefix(s.URL, "http://")
	})
	sshCalled := false
	d.env.SSH = func() (cardsclient.SSHConfig, error) {
		sshCalled = true
		return cardsclient.SSHConfig{}, io.ErrUnexpectedEOF
	}
	_, err := d.cards(t, "", "list")
	if !sshCalled || err == nil || len(d.requests) != 0 {
		t.Fatalf("an ssh:// url must go through the tunnel, never direct: ssh %v, err %v, requests %q", sshCalled, err, d.requests)
	}
}
