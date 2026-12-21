package cardsclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHConfig is how the tunnel authenticates to the ssh host and checks its
// key.
type SSHConfig struct {
	Auth    []ssh.AuthMethod
	HostKey ssh.HostKeyCallback
}

// UserSSHConfig authenticates with the ssh agent and the user's unencrypted
// default keys, and verifies the host against ~/.ssh/known_hosts.
func UserSSHConfig() (SSHConfig, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return SSHConfig{}, err
	}
	hostKey, err := knownhosts.New(filepath.Join(home, ".ssh", "known_hosts"))
	if err != nil {
		return SSHConfig{}, fmt.Errorf("ssh tunnel needs a known_hosts file to verify the line host: %w", err)
	}
	var signers []ssh.Signer
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		pem, err := os.ReadFile(filepath.Join(home, ".ssh", name))
		if err != nil {
			continue
		}
		if s, err := ssh.ParsePrivateKey(pem); err == nil { // encrypted keys come through the agent
			signers = append(signers, s)
		}
	}
	cfg := SSHConfig{HostKey: hostKey}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			cfg.Auth = append(cfg.Auth, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}
	if len(signers) > 0 {
		cfg.Auth = append(cfg.Auth, ssh.PublicKeys(signers...))
	}
	if len(cfg.Auth) == 0 {
		return SSHConfig{}, errors.New("no ssh credentials: start ssh-agent (SSH_AUTH_SOCK) or add an unencrypted ~/.ssh/id_ed25519")
	}
	return cfg, nil
}

// Tunnel is an open ssh port forward to a station.
type Tunnel struct {
	// URL is the local http url that reaches the station.
	URL    string
	client *ssh.Client
	ln     net.Listener
}

// Close stops listening and drops the ssh connection.
func (t *Tunnel) Close() error {
	return errors.Join(t.ln.Close(), t.client.Close())
}

// OpenTunnel connects to the host of an ssh://[user@]host[:port]/TARGET_HOST:
// TARGET_PORT line url and forwards a loopback listener to the target, as seen
// from that host. The returned Tunnel's URL speaks http to the station.
func OpenTunnel(ctx context.Context, lineURL string, cfg SSHConfig) (*Tunnel, error) {
	u, err := url.Parse(lineURL)
	if err != nil || u.Scheme != "ssh" || u.Hostname() == "" {
		return nil, fmt.Errorf("line url %q: want ssh://[user@]host[:port]/TARGET_HOST:PORT", redact(lineURL))
	}
	target := strings.TrimPrefix(u.Path, "/")
	if _, _, err := net.SplitHostPort(target); err != nil {
		return nil, fmt.Errorf("line url path %q: want TARGET_HOST:PORT", target)
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	login := u.User.Username()
	if login == "" {
		cur, err := user.Current()
		if err != nil {
			return nil, fmt.Errorf("ssh user: name one in the url (ssh://user@host/...): %w", err)
		}
		login = cur.Username
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, fmt.Errorf("ssh to the line host: %w", err)
	}
	sconn, chans, reqs, err := ssh.NewClientConn(conn, net.JoinHostPort(u.Hostname(), port), &ssh.ClientConfig{User: login, Auth: cfg.Auth, HostKeyCallback: cfg.HostKey})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("ssh to the line host: %w", err)
	}
	client := ssh.NewClient(sconn, chans, reqs)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		client.Close()
		return nil, err
	}
	go forward(ln, client, target)
	return &Tunnel{URL: "http://" + ln.Addr().String(), client: client, ln: ln}, nil
}

// forward relays each connection accepted on ln to target through client
// until ln is closed.
func forward(ln net.Listener, client *ssh.Client, target string) {
	for {
		local, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer local.Close()
			remote, err := client.Dial("tcp", target)
			if err != nil {
				return
			}
			defer remote.Close()
			done := make(chan struct{}, 2)
			go func() { io.Copy(remote, local); done <- struct{}{} }()
			go func() { io.Copy(local, remote); done <- struct{}{} }()
			<-done
		}()
	}
}

// redact drops the userinfo and path of a url that failed to parse, since
// the path names the station port.
func redact(raw string) string {
	if scheme, _, ok := strings.Cut(raw, "://"); ok {
		return scheme + "://…"
	}
	return "…"
}
