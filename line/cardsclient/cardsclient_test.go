package cardsclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func writeLinesToml(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lines.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const twoLines = `
[lines.alpha]
repo = "github.com/Org/alpha"
url = "http://127.0.0.1:1"
token = "keychain:alpha"

[lines.beta]
repo = "github.com/Org/beta"
url = "http://127.0.0.1:2"
token = "file:~/beta.token"
`

func TestPickMatchesTheRepoWhateverFormTheRemoteTakes(t *testing.T) {
	path := writeLinesToml(t, twoLines)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []string{
		"https://github.com/Org/beta.git",
		"git@github.com:Org/beta.git",
		"ssh://git@github.com/org/BETA",
		"https://user:pw@github.com/Org/beta/",
	} {
		name, _, err := cfg.Pick("", []string{"https://example.com/x/y", remote})
		if err != nil || name != "beta" {
			t.Errorf("remote %q: line %q, err %v; want beta", remote, name, err)
		}
	}
}

func TestPickUnknownRepoNamesLinesToml(t *testing.T) {
	path := writeLinesToml(t, twoLines)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = cfg.Pick("", []string{"git@github.com:Org/other.git"})
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "--line") {
		t.Fatalf("want an error naming %s and --line, got %v", path, err)
	}
	if _, _, err = cfg.Pick("gamma", nil); err == nil || !strings.Contains(err.Error(), "alpha, beta") {
		t.Fatalf("unknown --line must list the known lines, got %v", err)
	}
	if name, _, err := cfg.Pick("alpha", []string{"git@github.com:Org/other.git"}); err != nil || name != "alpha" {
		t.Fatalf("--line must override the remotes: %q, %v", name, err)
	}
}

func TestPickRefusesAnAmbiguousRepo(t *testing.T) {
	cfg, err := LoadConfig(writeLinesToml(t, twoLines+"\n[lines.beta2]\nrepo = \"github.com/Org/beta\"\nurl = \"http://x\"\ntoken = \"file:/t\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.Pick("", []string{"https://github.com/Org/beta"}); err == nil || !strings.Contains(err.Error(), "beta, beta2") {
		t.Fatalf("want an ambiguity error naming both lines, got %v", err)
	}
}

func TestLoadConfigRejectsMissingFileAndIncompleteLines(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "lines.toml")
	if _, err := LoadConfig(missing); err == nil || !strings.Contains(err.Error(), missing) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := LoadConfig(writeLinesToml(t, "[lines.a]\nrepo = \"h/o/r\"\n")); err == nil || !strings.Contains(err.Error(), "[lines.a]") {
		t.Errorf("incomplete line: %v", err)
	}
}

func TestResolveTokenFromKeychainAndFile(t *testing.T) {
	ctx := context.Background()
	keychain := func(_ context.Context, item string) (string, error) { return "kc-" + item + "\n", nil }
	if got, err := ResolveToken(ctx, "keychain:owner", keychain); err != nil || got != "kc-owner" {
		t.Errorf("keychain: %q, %v", got, err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tok")
	if err := os.WriteFile(path, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveToken(ctx, "file:"+path, keychain); err != nil || got != "file-token" {
		t.Errorf("file: %q, %v", got, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveToken(ctx, "file:"+path, keychain); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("group-readable token file must be refused, got %v", err)
	}
}

func TestResolveTokenRefusesABareToken(t *testing.T) {
	_, err := ResolveToken(context.Background(), "s3cret-token-value", nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("want a refusal that does not echo the value, got %v", err)
	}
}

// sshServer is an in-process ssh server for user "owner" that honours
// direct-tcpip forwarding, so the tunnel is proved without a real host.
func sshServer(t *testing.T) (addr string, hostKey ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	conf := &ssh.ServerConfig{PasswordCallback: func(m ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if m.User() == "owner" && string(pw) == "pw" {
			return nil, nil
		}
		return nil, io.ErrUnexpectedEOF
	}}
	conf.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSSH(conn, conf)
		}
	}()
	return ln.Addr().String(), signer.PublicKey()
}

func serveSSH(conn net.Conn, conf *ssh.ServerConfig) {
	sconn, chans, reqs, err := ssh.NewServerConn(conn, conf)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			nc.Reject(ssh.UnknownChannelType, "only forwarding")
			continue
		}
		var req struct {
			Host     string
			Port     uint32
			OrigHost string
			OrigPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
			nc.Reject(ssh.ConnectionFailed, "bad request")
			continue
		}
		target, err := net.Dial("tcp", net.JoinHostPort(req.Host, strconv.FormatUint(uint64(req.Port), 10)))
		if err != nil {
			nc.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			target.Close()
			continue
		}
		go ssh.DiscardRequests(chReqs)
		go func() { io.Copy(target, ch); target.Close() }()
		go func() { io.Copy(ch, target); ch.Close() }()
	}
}

func TestTunnelForwardsHTTPToTheStationPort(t *testing.T) {
	station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "station says "+r.URL.Path)
	}))
	defer station.Close()
	sshAddr, hostKey := sshServer(t)
	cfg := SSHConfig{Auth: []ssh.AuthMethod{ssh.Password("pw")}, HostKey: ssh.FixedHostKey(hostKey)}

	tun, err := OpenTunnel(context.Background(), "ssh://owner@"+sshAddr+"/"+strings.TrimPrefix(station.URL, "http://"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	resp, err := http.Get(tun.URL + "/v1/cards")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "station says /v1/cards" {
		t.Fatalf("through the tunnel got %q", body)
	}
}

func TestTunnelRejectsAnUnknownHostKey(t *testing.T) {
	sshAddr, _ := sshServer(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(other)
	cfg := SSHConfig{Auth: []ssh.AuthMethod{ssh.Password("pw")}, HostKey: ssh.FixedHostKey(otherSigner.PublicKey())}
	if _, err := OpenTunnel(context.Background(), "ssh://owner@"+sshAddr+"/127.0.0.1:1", cfg); err == nil {
		t.Fatal("a host whose key is not the trusted one must be refused")
	}
}

func TestOpenTunnelRejectsMalformedURLWithoutEchoingIt(t *testing.T) {
	_, err := OpenTunnel(context.Background(), "ssh://secret-host.example/no-port", SSHConfig{})
	if err == nil || strings.Contains(err.Error(), "secret-host") {
		t.Fatalf("want a rejection that does not echo the path/host, got %v", err)
	}
}
