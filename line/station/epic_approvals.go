package station

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Fewbytes/sweatshop/line/constitution"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// MaxPreApproval bounds how long the king may pre-approve an epic's future
// cards; a longer window would be a standing delegation, which belongs in the
// constitution.
const MaxPreApproval = 72 * time.Hour

// EpicApprovals is the line's ledger of epics the king approved, persisted as
// JSON in the line dir. Only serve writes it (from the king's approval on the
// channel), so unlike the line label, which any agent may set, an entry proves
// the king approved that epic. Features and tasks inherit an epic's approval
// through an Inherit delegation only while the epic is listed here and open.
type EpicApprovals struct {
	Path string
	Now  func() time.Time // nil: time.Now; tests inject a clock

	mu sync.Mutex
}

type epicApprovalsFile struct {
	// Epics maps an epic ID to the channel event that approved it.
	Epics map[string]string `json:"epics"`
	// PreApproved maps an epic ID to the king's pre-approval of the cards
	// created under it until the window ends.
	PreApproved map[string]preApproval `json:"pre_approved,omitempty"`
}

type preApproval struct {
	Via     string    `json:"via"`
	Expires time.Time `json:"expires"`
}

func (e *EpicApprovals) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *EpicApprovals) load() (epicApprovalsFile, error) {
	var f epicApprovalsFile
	data, err := os.ReadFile(e.Path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	return f, json.Unmarshal(data, &f)
}

func (e *EpicApprovals) save(f epicApprovalsFile) error {
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.Path), 0o700); err != nil {
		return err
	}
	tmp := e.Path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, e.Path)
}

// Approve records epic id as approved via the named channel event.
func (e *EpicApprovals) Approve(id, via string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := e.load()
	if err != nil {
		return err
	}
	if f.Epics == nil {
		f.Epics = map[string]string{}
	}
	f.Epics[id] = via
	return e.save(f)
}

// PreApprove records the king's pre-approval of cards created under epic id
// for the next d, via the named channel event. d must be within MaxPreApproval.
func (e *EpicApprovals) PreApprove(id, via string, d time.Duration) error {
	if d <= 0 || d > MaxPreApproval {
		return fmt.Errorf("pre-approval window %s: want 1h..%s", d, MaxPreApproval)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := e.load()
	if err != nil {
		return err
	}
	if f.PreApproved == nil {
		f.PreApproved = map[string]preApproval{}
	}
	f.PreApproved[id] = preApproval{Via: via, Expires: e.now().Add(d)}
	return e.save(f)
}

// PreApproval returns the unexpired pre-approval of epic id, if any.
func (e *EpicApprovals) PreApproval(id string) (via string, ok bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := e.load()
	if err != nil {
		return "", false, err
	}
	p, found := f.PreApproved[id]
	if !found || !e.now().Before(p.Expires) {
		return "", false, nil
	}
	return p.Via, true, nil
}

// Revoke drops epic id's approval; revoking an unapproved epic is a no-op.
func (e *EpicApprovals) Revoke(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := e.load()
	if err != nil {
		return err
	}
	_, approved := f.Epics[id]
	_, pre := f.PreApproved[id]
	if !approved && !pre {
		return nil
	}
	delete(f.Epics, id)
	delete(f.PreApproved, id)
	return e.save(f)
}

// Approved reports whether epic id is in the ledger.
func (e *EpicApprovals) Approved(id string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := e.load()
	if err != nil {
		return false, err
	}
	_, ok := f.Epics[id]
	return ok, nil
}

// underApprovedEpic returns the first ancestor that is a ledgered epic still
// open, or "" when there is none. A closed epic loses its approval for good, so reopening it
// needs the king again.
func (s *Server) underApprovedEpic(ctx context.Context, cards Cards, ancestors []string) (string, error) {
	if s.Epics == nil {
		return "", nil
	}
	for _, anc := range ancestors {
		approved, err := s.Epics.Approved(anc)
		if err != nil {
			return "", err
		}
		if !approved {
			continue
		}
		raw, err := cards.Show(ctx, anc)
		if err != nil {
			return "", err
		}
		var epic struct {
			Type   string `json:"issue_type"`
			Status string `json:"status"`
		}
		if !unmarshalIssue(raw, &epic) || epic.Type != constitution.EpicType {
			continue
		}
		if epic.Status == "closed" {
			if err := s.Epics.Revoke(anc); err != nil {
				return "", err
			}
			continue
		}
		return anc, nil
	}
	return "", nil
}

// preApprovedEpic returns the channel event that pre-approved the first open
// ancestor epic whose pre-approval window is still running. Unlike
// underApprovedEpic it needs no constitution delegation: the king's own
// message, bounded to one epic and MaxPreApproval, is the authority.
func (s *Server) preApprovedEpic(ctx context.Context, cards Cards, ancestors []string) (string, bool, error) {
	if s.Epics == nil {
		return "", false, nil
	}
	for _, anc := range ancestors {
		via, ok, err := s.Epics.PreApproval(anc)
		if err != nil {
			return "", false, err
		}
		if !ok {
			continue
		}
		raw, err := cards.Show(ctx, anc)
		if err != nil {
			return "", false, err
		}
		var epic struct {
			Type   string `json:"issue_type"`
			Status string `json:"status"`
		}
		if unmarshalIssue(raw, &epic) && epic.Type == constitution.EpicType && epic.Status != "closed" {
			return via, true, nil
		}
	}
	return "", false, nil
}

// revokeEpicApproval drops id's approval when it closes.
func (s *Server) revokeEpicApproval(id string) error {
	if s.Epics == nil {
		return nil
	}
	return s.Epics.Revoke(id)
}
