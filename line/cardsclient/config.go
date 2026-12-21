// Package cardsclient is the owner's side of `sweatshop cards`: it reads the
// per-user lines.toml, picks the line a checkout belongs to, resolves its
// token and, for ssh:// line urls, opens the tunnel to the station port.
// Nothing here is committed to a repository: hosts, ports and tokens live in
// the user's config and keychain only.
package cardsclient

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/pelletier/go-toml/v2"
)

// LineEntry is one [lines.<name>] table of lines.toml.
type LineEntry struct {
	// Repo is the project the line serves, e.g. "github.com/Org/repo".
	Repo string `toml:"repo"`
	// URL is http(s)://host:port, or ssh://[user@]host[:port]/TARGET_HOST:PORT
	// for a station reachable only through an ssh tunnel.
	URL string `toml:"url"`
	// Token is "keychain:<item>" or "file:<path>"; see ResolveToken.
	Token string `toml:"token"`
}

// Config is the parsed lines.toml.
type Config struct {
	Lines map[string]LineEntry `toml:"lines"`
	path  string
}

// ConfigPath is the per-user lines.toml: $XDG_CONFIG_HOME/sweatshop or
// ~/.config/sweatshop.
func ConfigPath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate lines.toml: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "sweatshop", "lines.toml"), nil
}

// LoadConfig reads and validates the lines.toml at path.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("%s does not exist; create it with a [lines.<name>] table holding repo, url and token", path)
	}
	if err != nil {
		return Config{}, err
	}
	cfg := Config{path: path}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, l := range cfg.Lines {
		if l.Repo == "" || l.URL == "" || l.Token == "" {
			return Config{}, fmt.Errorf("%s: [lines.%s] needs repo, url and token", path, name)
		}
	}
	return cfg, nil
}

// Pick chooses the line for a checkout whose git remotes are remotes. A
// non-empty override names the line directly and skips the match. It fails,
// naming lines.toml, when no line serves any of the remotes or several do.
func (c Config) Pick(override string, remotes []string) (string, LineEntry, error) {
	if override != "" {
		l, ok := c.Lines[override]
		if !ok {
			return "", LineEntry{}, fmt.Errorf("no line %q in %s (have: %s)", override, c.path, c.names())
		}
		return override, l, nil
	}
	var hits []string
	for name, l := range c.Lines {
		for _, r := range remotes {
			if sameRepo(l.Repo, r) {
				hits = append(hits, name)
				break
			}
		}
	}
	sort.Strings(hits)
	switch len(hits) {
	case 1:
		return hits[0], c.Lines[hits[0]], nil
	case 0:
		return "", LineEntry{}, fmt.Errorf("no line in %s serves this repository (remotes: %s); add a [lines.<name>] with its repo, or pass --line", c.path, strings.Join(remotes, ", "))
	}
	return "", LineEntry{}, fmt.Errorf("lines %s in %s all serve this repository; pass --line", strings.Join(hits, ", "), c.path)
}

func (c Config) names() string {
	names := make([]string, 0, len(c.Lines))
	for n := range c.Lines {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// sameRepo reports whether git remote url names the repo "host/Org/repo",
// whatever its form: https://host/Org/repo.git, git@host:Org/repo.git or
// ssh://git@host/Org/repo. Host and path compare case-insensitively.
func sameRepo(repo, remote string) bool {
	return strings.EqualFold(canonicalRepo(repo), canonicalRepo(remote))
}

func canonicalRepo(s string) string {
	s = strings.TrimSpace(s)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	if at := strings.LastIndex(s, "@"); at >= 0 {
		s = s[at+1:]
	}
	if host, path, ok := strings.Cut(s, ":"); ok && !strings.Contains(host, "/") {
		s = host + "/" + strings.TrimLeft(path, "/") // scp-like git@host:Org/repo
	}
	s = strings.TrimSuffix(strings.TrimRight(s, "/"), ".git")
	return s
}

// RemoteURLs lists the urls of every git remote of the checkout containing
// dir.
func RemoteURLs(dir string) ([]string, error) {
	repo, err := git.PlainOpenWithOptions(dir, &git.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return nil, fmt.Errorf("%s is not inside a git checkout (use --line to name a line): %w", dir, err)
	}
	remotes, err := repo.Remotes()
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, r := range remotes {
		urls = append(urls, r.Config().URLs...)
	}
	return urls, nil
}
