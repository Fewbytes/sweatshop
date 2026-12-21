package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Fewbytes/sweatshop/line/cardsclient"
	"github.com/Fewbytes/sweatshop/line/station"
)

// cardsEnv is what `sweatshop cards` takes from the user's machine; tests
// replace it.
type cardsEnv struct {
	Dir        string // checkout whose git remotes pick the line
	ConfigPath string // lines.toml
	Keychain   cardsclient.Keychain
	SSH        func() (cardsclient.SSHConfig, error)
}

// userCardsEnv is the real machine: the cwd, the per-user lines.toml, the
// system keychain and the user's ssh credentials.
func userCardsEnv() (cardsEnv, error) {
	path, err := cardsclient.ConfigPath()
	if err != nil {
		return cardsEnv{}, err
	}
	return cardsEnv{Dir: ".", ConfigPath: path, Keychain: cardsclient.SystemKeychain, SSH: cardsclient.UserSSHConfig}, nil
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// cardsClient connects to the line for the checkout in env.Dir (or the line
// named by override) and returns the station client and a close function for
// its tunnel.
func cardsClient(ctx context.Context, env cardsEnv, override string) (station.Client, func(), error) {
	cfg, err := cardsclient.LoadConfig(env.ConfigPath)
	if err != nil {
		return station.Client{}, nil, err
	}
	var remotes []string
	if override == "" {
		if remotes, err = cardsclient.RemoteURLs(env.Dir); err != nil {
			return station.Client{}, nil, err
		}
	}
	name, line, err := cfg.Pick(override, remotes)
	if err != nil {
		return station.Client{}, nil, err
	}
	token, err := cardsclient.ResolveToken(ctx, line.Token, env.Keychain)
	if err != nil {
		return station.Client{}, nil, fmt.Errorf("line %s: %w", name, err)
	}
	c := station.Client{URL: line.URL, Token: token}
	closeTunnel := func() {}
	if strings.HasPrefix(line.URL, "ssh://") {
		sshCfg, err := env.SSH()
		if err != nil {
			return station.Client{}, nil, fmt.Errorf("line %s: %w", name, err)
		}
		tunnel, err := cardsclient.OpenTunnel(ctx, line.URL, sshCfg)
		if err != nil {
			return station.Client{}, nil, fmt.Errorf("line %s: %w", name, err)
		}
		c.URL, closeTunnel = tunnel.URL, func() { tunnel.Close() }
	}
	return c, closeTunnel, nil
}

// cardsCommand implements `sweatshop cards [--line NAME] CMD ...`, the
// owner's card client; descriptions, comments and reasons come on stdin.
func cardsCommand(args []string, stdin io.Reader, stdout io.Writer, env cardsEnv) error {
	var override string
	if len(args) >= 2 && args[0] == "--line" {
		override, args = args[1], args[2:]
	}
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("cards "+cmd, flag.ContinueOnError)
	var (
		filter    station.ListFilter
		nc        station.NewCard
		labels    station.LabelChange
		title     string
		priority  int
		blocker   string
		wantID    = true
		readStdin = false
	)
	switch cmd {
	case "list", "ready":
		wantID = false
		fs.StringVar(&filter.Status, "status", "", "filter by status")
		fs.StringVar(&filter.Label, "label", "", "filter by label")
		fs.StringVar(&filter.Parent, "parent", "", "filter by parent card")
		filter.Ready = cmd == "ready"
	case "create":
		wantID, readStdin = false, true
		fs.StringVar(&nc.Title, "title", "", "card title")
		fs.StringVar(&nc.Type, "type", "", "bug|feature|task|epic|chore")
		fs.IntVar(&nc.Priority, "priority", 2, "priority 0..4")
		fs.StringVar(&nc.Parent, "parent", "", "parent card")
		fs.StringVar(&nc.Acceptance, "acceptance", "", "acceptance criteria")
		fs.Var((*stringList)(&nc.Labels), "label", "label to set (repeatable)")
		fs.Var((*stringList)(&nc.BlockedBy), "blocked-by", "card that blocks this one (repeatable)")
		fs.Var((*stringList)(&nc.Blocks), "blocks", "card this one blocks (repeatable)")
		fs.BoolVar(&nc.Approve, "approve", false, "put the card on the line")
	case "comment", "close", "reopen":
		readStdin = true
	case "label":
		fs.Var((*stringList)(&labels.Add), "add", "label to add (repeatable)")
		fs.Var((*stringList)(&labels.Remove), "remove", "label to remove (repeatable)")
	case "update":
		fs.StringVar(&title, "title", "", "new title")
		fs.IntVar(&priority, "priority", 0, "new priority 0..4")
	case "dep":
		fs.StringVar(&blocker, "on", "", "card that must close first")
	case "show", "approve":
	default:
		return errors.New(usage)
	}
	// The ID comes first, as in `line cards label`, because flag parsing stops at it.
	var id string
	if wantID {
		if len(args) == 0 {
			return errors.New(usage)
		}
		id, args = args[0], args[1:]
	}
	if err := parseWithoutOperands(fs, args); err != nil {
		return err
	}
	var text string
	if readStdin {
		raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			return err
		}
		text = strings.TrimRight(string(raw), "\n")
	}

	ctx := context.Background()
	c, closeTunnel, err := cardsClient(ctx, env, override)
	if err != nil {
		return err
	}
	defer closeTunnel()

	var out []byte
	switch cmd {
	case "list", "ready":
		out, err = c.CardsList(ctx, filter)
	case "show":
		out, err = c.CardShow(ctx, id)
	case "create":
		nc.Description = text
		out, err = c.CardCreate(ctx, nc)
	case "comment":
		out, err = c.CardComment(ctx, id, text)
	case "label":
		if err = c.CardLabels(ctx, id, labels); err == nil {
			out = []byte("labelled " + id)
		}
	case "update":
		var u station.CardUpdate
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "title":
				u.Title = &title
			case "priority":
				u.Priority = &priority
			}
		})
		if err = c.CardUpdate(ctx, id, u); err == nil {
			out = []byte("updated " + id)
		}
	case "close":
		if err = c.CardClose(ctx, id, text); err == nil {
			out = []byte("closed " + id)
		}
	case "reopen":
		if err = c.CardReopen(ctx, id, text); err == nil {
			out = []byte("reopened " + id)
		}
	case "approve":
		if err = c.CardApprove(ctx, id); err == nil {
			out = []byte("approved " + id)
		}
	case "dep":
		if blocker == "" {
			return errors.New("cards dep ID --on BLOCKER: name the card that must close first")
		}
		if err = c.CardDepend(ctx, id, blocker); err == nil {
			out = []byte(id + " now waits on " + blocker)
		}
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", bytes.TrimRight(out, "\n"))
	return err
}
