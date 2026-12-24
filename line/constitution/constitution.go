// Package constitution loads the line's rules. v0 holds only what the witness
// and merge guard need: trusted witness keys, required checks, the check
// runner, and role-gated paths.
package constitution

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Fewbytes/sweatshop/line/attest"
	"github.com/pelletier/go-toml/v2"
)

var Roles = []string{"maker", "andon", "kaizen", "gemba", "viceroy", "heijunka", "owner"}

type Constitution struct {
	Trust  Trust  `toml:"trust"`
	Checks Checks `toml:"checks"`
	Runner Runner `toml:"runner"`
	Guards Guards `toml:"guards"`
	// Optional: absent means no king channel, no delegations, no succession.
	Sovereign Sovereign `toml:"sovereign"`
	// Optional: further kings beside Sovereign, as [[co_sovereign]] tables.
	// Each holds the same authority; one king's word is enough for everything,
	// including proposals that change this list.
	CoSovereigns []Sovereign `toml:"co_sovereign,omitempty"`
	Channel      Channel     `toml:"channel"`
	Viceroy      Viceroy     `toml:"viceroy"`
	Cards        Cards       `toml:"cards"`
	// Optional: absent means the default CI-time targets.
	CITime CITime `toml:"ci_time"`
	// Optional: absent means no token limits.
	Budgets []Budget `toml:"budgets,omitempty"`
	// Optional: absent means no station may request a workload.
	Workloads Workloads `toml:"workloads"`
	// Optional: absent means no deploy trigger is on.
	Deploys Deploys `toml:"deploys"`
	// Optional: absent means the line's own remote.git and no mirrors.
	// Changing it is the king's call (proposals need his approval).
	Remotes []Remote `toml:"remotes"`
}

// Defaults of the CI-time targets kaizen holds the line to.
const (
	DefaultCITimeWindow       = 7 * 24 * time.Hour
	DefaultCITimeP50Target    = 10 * time.Minute
	DefaultCITimeSpreadTarget = 1.5
	DefaultCITimeTimeoutShare = 0.5
)

// CITime sets the CI-time targets of kaizen's ci-time signal. Every field is
// optional; an empty one means its default.
type CITime struct {
	// Window is the span of the current and of the previous window the signal
	// compares (Go duration, default DefaultCITimeWindow).
	Window string `toml:"window,omitempty"`
	// P50Target is the median run time a check should stay under (Go duration,
	// default DefaultCITimeP50Target).
	P50Target string `toml:"p50_target,omitempty"`
	// SpreadTarget bounds p95/p50 (default DefaultCITimeSpreadTarget).
	SpreadTarget float64 `toml:"spread_target,omitempty"`
	// TimeoutShare bounds p95 as a share of checks.timeout (default
	// DefaultCITimeTimeoutShare).
	TimeoutShare float64 `toml:"timeout_share,omitempty"`
}

// WindowDuration is the comparison window with the default applied.
func (c CITime) WindowDuration() time.Duration {
	return durationOrDefault(c.Window, DefaultCITimeWindow)
}

// P50Duration is the median target with the default applied.
func (c CITime) P50Duration() time.Duration {
	return durationOrDefault(c.P50Target, DefaultCITimeP50Target)
}

// SpreadLimit is the p95/p50 target with the default applied.
func (c CITime) SpreadLimit() float64 {
	if c.SpreadTarget > 0 {
		return c.SpreadTarget
	}
	return DefaultCITimeSpreadTarget
}

// TimeoutShareLimit is the p95-to-timeout target with the default applied.
func (c CITime) TimeoutShareLimit() float64 {
	if c.TimeoutShare > 0 {
		return c.TimeoutShare
	}
	return DefaultCITimeTimeoutShare
}

// durationOrDefault parses a duration Parse already validated.
func durationOrDefault(value string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(value); err == nil && d > 0 {
		return d
	}
	return def
}

func (c CITime) validate() error {
	for name, value := range map[string]string{"window": c.Window, "p50_target": c.P50Target} {
		if value == "" {
			continue
		}
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return fmt.Errorf("ci_time.%s %q: want a positive duration like 10m", name, value)
		}
	}
	if c.SpreadTarget != 0 && c.SpreadTarget < 1 {
		return fmt.Errorf("ci_time.spread_target %g: want at least 1 (p95 cannot be below p50)", c.SpreadTarget)
	}
	if c.TimeoutShare < 0 || c.TimeoutShare > 1 {
		return fmt.Errorf("ci_time.timeout_share %g: want a share of the timeout between 0 and 1", c.TimeoutShare)
	}
	return nil
}

// DefaultCommentCap is the comments an agent may leave on its own card per run.
const DefaultCommentCap = 5

// Cards sets what agents may do to their own cards through the station API.
type Cards struct {
	// CommentCap bounds comments per card run; 0 means DefaultCommentCap.
	CommentCap int `toml:"comment_cap,omitempty"`
	// NeedsTimeout (Go duration) is how long a needs:<role> card may sit
	// untouched before heijunka triages it; empty means DefaultNeedsTimeout.
	NeedsTimeout string `toml:"needs_timeout,omitempty"`
}

// DefaultNeedsTimeout is how long a needs:<role> card may wait unanswered.
const DefaultNeedsTimeout = 24 * time.Hour

// NeedsTimeoutOrDefault is the stale-needs timeout with the default applied.
// Parse rejects malformed values, so a bad one here can only come from code.
func (c Cards) NeedsTimeoutOrDefault() time.Duration {
	if d, err := time.ParseDuration(c.NeedsTimeout); err == nil && d > 0 {
		return d
	}
	return DefaultNeedsTimeout
}

// CommentCapOrDefault is the per-run comment cap with the default applied.
func (c Cards) CommentCapOrDefault() int {
	if c.CommentCap == 0 {
		return DefaultCommentCap
	}
	return c.CommentCap
}

// Sovereign is a king: one of the identities whose channel messages carry
// authority. Discord is a Discord user ID.
type Sovereign struct {
	Name    string `toml:"name"`
	Discord string `toml:"discord"`
}

// Sovereigns lists every king: Sovereign (when set) then CoSovereigns.
func (c Constitution) Sovereigns() []Sovereign {
	var all []Sovereign
	if c.Sovereign != (Sovereign{}) {
		all = append(all, c.Sovereign)
	}
	return append(all, c.CoSovereigns...)
}

// Channel is where the king and the viceroy talk.
type Channel struct {
	Kind    string `toml:"kind"`
	Channel string `toml:"channel"`
	// Transport is how serve receives channel events: TransportPoll (the
	// default when empty) or TransportGateway.
	Transport string `toml:"transport"`
}

const (
	TransportPoll    = "poll"
	TransportGateway = "gateway"
)

// EpicType is the issue type that needs the king's approval and whose
// approval descendants inherit.
const EpicType = "epic"

type Viceroy struct {
	Succession  bool         `toml:"succession"`
	Delegations []Delegation `toml:"delegations"`
	// Labels is the complete list of labels the viceroy may add to and
	// remove from cards; the station allows no other. An entry ending in
	// "*" matches every label with that prefix.
	Labels []string `toml:"labels,omitempty"`
	// PresignMaxTTL (Go duration) caps how long a presigned report link the
	// viceroy requests may live; empty means DefaultPresignMaxTTL.
	PresignMaxTTL string `toml:"presign_max_ttl,omitempty"`
}

// DefaultPresignMaxTTL is the longest presigned report link when the
// constitution does not say otherwise.
const DefaultPresignMaxTTL = time.Hour

// PresignMaxTTLOrDefault is the presigned-link lifetime cap with the default
// applied. Parse rejects malformed values, so a bad one here can only come
// from code.
func (v Viceroy) PresignMaxTTLOrDefault() time.Duration {
	if d, err := time.ParseDuration(v.PresignMaxTTL); err == nil && d > 0 {
		return d
	}
	return DefaultPresignMaxTTL
}

// MayLabel reports whether the viceroy's Labels list covers label.
func (v Viceroy) MayLabel(label string) bool {
	return slices.ContainsFunc(v.Labels, func(l string) bool {
		if prefix, ok := strings.CutSuffix(l, "*"); ok {
			return strings.HasPrefix(label, prefix)
		}
		return l == label
	})
}

// Delegation grants the viceroy one bounded power without the king: either
// offering matching cards (Offer = "line") or closing them (Close). An offer
// matches a card by issue type, by having Parent in its ancestor chain, or
// (Inherit) by having an approved epic in its ancestor chain; epics are never
// covered by Inherit. A close matches the listed IDs, descendants of Parent, cards of a listed issue
// type, or cards carrying a listed label; with All it matches only cards that
// satisfy every category the delegation lists. Types are the safer category:
// any agent may set a label, while a card's issue type is harder to game.
// ExceptLabels carves cards out of a close (andon cards share the bug type,
// so only their label tells them apart), and Expires, when set, ends it.
type Delegation struct {
	Offer  string   `toml:"offer"`
	Close  bool     `toml:"close"`
	Types  []string `toml:"types"`
	Parent string   `toml:"parent"`
	// Inherit offers any non-epic card with an approved epic among its
	// ancestors. Approval comes from the station's ledger, not a label.
	Inherit bool     `toml:"inherit"`
	IDs     []string `toml:"ids"`
	Labels  []string `toml:"labels"`
	// All, ExceptLabels and Expires apply to close delegations only.
	All          bool      `toml:"all"`
	ExceptLabels []string  `toml:"except_labels"`
	Expires      time.Time `toml:"expires"`
}

// Delegates reports whether some offer delegation covers a card of cardType
// whose ancestor chain is given. underApprovedEpic says some ancestor is an
// epic the king approved; only an Inherit delegation consults it.
func (c Constitution) Delegates(cardType string, ancestors []string, underApprovedEpic bool) bool {
	for _, d := range c.Viceroy.Delegations {
		if d.Offer != "line" {
			continue
		}
		if cardType != "" && slices.Contains(d.Types, cardType) {
			return true
		}
		if d.Parent != "" && slices.Contains(ancestors, d.Parent) {
			return true
		}
		if d.Inherit && underApprovedEpic && cardType != EpicType {
			return true
		}
	}
	return false
}

// DelegatesClose reports whether some close delegation, unexpired at now,
// covers card id, given its issue type, labels and ancestor chain.
func (c Constitution) DelegatesClose(id, cardType string, labels, ancestors []string, now time.Time) bool {
	for _, d := range c.Viceroy.Delegations {
		if !d.Close || (!d.Expires.IsZero() && !now.Before(d.Expires)) {
			continue
		}
		if slices.ContainsFunc(labels, func(l string) bool { return slices.Contains(d.ExceptLabels, l) }) {
			continue
		}
		matches := []struct {
			listed, hit bool
		}{
			{len(d.IDs) > 0, slices.Contains(d.IDs, id)},
			{d.Parent != "", slices.Contains(ancestors, d.Parent)},
			{len(d.Types) > 0, cardType != "" && slices.Contains(d.Types, cardType)},
			{len(d.Labels) > 0, slices.ContainsFunc(labels, func(l string) bool { return slices.Contains(d.Labels, l) })},
		}
		covered := d.All
		for _, m := range matches {
			if d.All && m.listed && !m.hit {
				covered = false
			}
			if !d.All && m.hit {
				covered = true
			}
		}
		if covered {
			return true
		}
	}
	return false
}

var (
	digits = regexp.MustCompile(`^[0-9]+$`)
	cardID = regexp.MustCompile(`^[a-z0-9-]+(\.[0-9]+)*$`)
)

func (c Constitution) validateGovernance() error {
	if err := c.validateBudgets(); err != nil {
		return err
	}
	if err := c.validateWorkloads(); err != nil {
		return err
	}
	if c.Cards.CommentCap < 0 {
		return fmt.Errorf("cards.comment_cap %d: must be positive", c.Cards.CommentCap)
	}
	if c.Cards.NeedsTimeout != "" {
		if d, err := time.ParseDuration(c.Cards.NeedsTimeout); err != nil || d <= 0 {
			return fmt.Errorf("cards.needs_timeout %q: want a positive duration like 24h", c.Cards.NeedsTimeout)
		}
	}
	ch := c.Channel
	seenKings := map[string]bool{}
	for _, s := range c.Sovereigns() {
		if !digits.MatchString(s.Discord) {
			return fmt.Errorf("sovereign %q discord %q: want a Discord user ID (digits only)", s.Name, s.Discord)
		}
		if seenKings[s.Discord] {
			return fmt.Errorf("sovereign %q: Discord user ID %s is listed twice; list each king once", s.Name, s.Discord)
		}
		seenKings[s.Discord] = true
	}
	if ch != (Channel{}) {
		if ch.Kind != "discord" {
			return fmt.Errorf("channel.kind %q: want discord", ch.Kind)
		}
		if !digits.MatchString(ch.Channel) {
			return fmt.Errorf("channel.channel %q: want a Discord channel ID (digits only)", ch.Channel)
		}
		if !slices.Contains([]string{"", TransportPoll, TransportGateway}, ch.Transport) {
			return fmt.Errorf("channel.transport %q: want %q or %q", ch.Transport, TransportPoll, TransportGateway)
		}
	}
	if slices.Contains(c.Viceroy.Labels, "") {
		return errors.New("viceroy.labels: empty label")
	}
	if c.Viceroy.PresignMaxTTL != "" {
		if d, err := time.ParseDuration(c.Viceroy.PresignMaxTTL); err != nil || d <= 0 {
			return fmt.Errorf("viceroy.presign_max_ttl %q: want a positive duration like 1h", c.Viceroy.PresignMaxTTL)
		}
	}
	for i, d := range c.Viceroy.Delegations {
		if d.Close {
			if d.Offer != "" || d.Inherit {
				return fmt.Errorf("viceroy.delegations[%d]: close takes only ids, parent, types or labels", i)
			}
			if len(d.IDs) == 0 && d.Parent == "" && len(d.Types) == 0 && len(d.Labels) == 0 {
				return fmt.Errorf("viceroy.delegations[%d]: close needs ids, parent, types or labels", i)
			}
			for _, id := range d.IDs {
				if !cardID.MatchString(id) {
					return fmt.Errorf("viceroy.delegations[%d].ids %q: not a card id", i, id)
				}
			}
		} else {
			if d.All || len(d.ExceptLabels) > 0 || !d.Expires.IsZero() {
				return fmt.Errorf("viceroy.delegations[%d]: all, except_labels and expires apply only to a close delegation", i)
			}
			if d.Offer != "line" {
				return fmt.Errorf("viceroy.delegations[%d].offer %q: want line (or close = true)", i, d.Offer)
			}
			if len(d.IDs) > 0 {
				return fmt.Errorf("viceroy.delegations[%d].ids: only a close delegation takes ids", i)
			}
			if len(d.Labels) > 0 {
				return fmt.Errorf("viceroy.delegations[%d].labels: only a close delegation takes labels", i)
			}
			if len(d.Types) == 0 && d.Parent == "" && !d.Inherit {
				return fmt.Errorf("viceroy.delegations[%d]: needs types, parent or inherit", i)
			}
		}
		if slices.Contains(d.Labels, "") {
			return fmt.Errorf("viceroy.delegations[%d].labels: empty label", i)
		}
		if slices.Contains(d.ExceptLabels, "") {
			return fmt.Errorf("viceroy.delegations[%d].except_labels: empty label", i)
		}
		if slices.Contains(d.Types, "") {
			return fmt.Errorf("viceroy.delegations[%d].types: empty issue type", i)
		}
		if d.Parent != "" && !cardID.MatchString(d.Parent) {
			return fmt.Errorf("viceroy.delegations[%d].parent %q: not a card id", i, d.Parent)
		}
	}
	return nil
}

// Trust.Level labels how far check environments can be trusted. Signatures
// are verified at every level; "none" only permits host-local check runs.
type Trust struct {
	Level string       `toml:"level"`
	Keys  []TrustedKey `toml:"keys"`
}

type TrustedKey struct {
	Name      string `toml:"name"`
	PublicKey string `toml:"public_key"`
	// Roles limits which roles this key may attest as. Empty means any role.
	Roles []string `toml:"roles"`
}

type Checks struct {
	Required []Check `toml:"required"`
	// Timeout bounds each check run (Go duration, default DefaultCheckTimeout).
	// A run that hits it is a runner error: the witness signs nothing, so a
	// hung or starved check can never become signed evidence of failure.
	Timeout string `toml:"timeout,omitempty"`
	// WarnAfter is how long a check may run before the line warns on the
	// channel that it is getting close to Timeout (Go duration, default
	// DefaultWarnAfterFraction of the timeout in force).
	WarnAfter string `toml:"warn_after,omitempty"`
	// ColdTimeout bounds each check run of a cold run (Go duration, default
	// defaultColdCheckTimeout): empty caches make the checks download and
	// compile everything, which takes longer than a warm run.
	ColdTimeout string `toml:"cold_timeout,omitempty"`
	// DocsPaths are the path patterns (MatchPath syntax) of documentation. A
	// commit is docs-only when it changes at least one path and every changed
	// path matches one; checks marked SkipForDocsOnly do not run for it.
	DocsPaths []string `toml:"docs_paths,omitempty"`
}

// DocsOnly reports whether every one of the changed paths is documentation. An
// empty change is not docs-only.
func (c Checks) DocsOnly(changed []string) bool {
	return len(changed) > 0 && !slices.ContainsFunc(changed, func(p string) bool {
		return !slices.ContainsFunc(c.DocsPaths, func(pattern string) bool { return MatchPath(pattern, p) })
	})
}

const (
	DefaultCheckTimeout     = 30 * time.Minute
	defaultColdCheckTimeout = 2 * time.Hour
)

// DefaultWarnAfterFraction is the part of a check's timeout after which the
// line warns when checks.warn_after is not set.
const DefaultWarnAfterFraction = 0.6

// WarnAfterDuration is how long a check with the given timeout may run before
// the line warns; empty means DefaultWarnAfterFraction of the timeout. Parse
// rejects malformed values.
func (c Checks) WarnAfterDuration(timeout time.Duration) time.Duration {
	if d, err := time.ParseDuration(c.WarnAfter); err == nil && d > 0 {
		return d
	}
	return time.Duration(float64(timeout) * DefaultWarnAfterFraction)
}

// ColdTimeoutDuration is the per-check timeout of a cold run; empty means the
// default. Parse rejects malformed values.
func (c Checks) ColdTimeoutDuration() time.Duration {
	if d, err := time.ParseDuration(c.ColdTimeout); err == nil && d > 0 {
		return d
	}
	return defaultColdCheckTimeout
}

// TimeoutDuration is the per-check timeout; empty means the default. Parse
// rejects malformed values, so a bad one here can only come from code.
func (c Checks) TimeoutDuration() time.Duration {
	if d, err := time.ParseDuration(c.Timeout); err == nil && d > 0 {
		return d
	}
	return DefaultCheckTimeout
}

type Check struct {
	Name    string `toml:"name"`
	Command string `toml:"command"`
	// SkipForDocsOnly lets the witness skip this check, and the guard accept
	// the skip, when the commit changed only Checks.DocsPaths. The skip is
	// recorded in the attestation (attest.CheckResult.Skipped).
	SkipForDocsOnly bool `toml:"skip_for_docs_only,omitempty"`
}

type Runner struct {
	Kind   string `toml:"kind"`
	Engine string `toml:"engine"`
	Image  string `toml:"image"`
	// Resource ceilings for container check runs (engine syntax: --memory,
	// --pids-limit, --cpus). Empty or zero means the default in Limits.
	Memory string `toml:"memory,omitempty"`
	Pids   int    `toml:"pids,omitempty"`
	CPUs   string `toml:"cpus,omitempty"`
}

// Limits are the resource ceilings a container check run gets.
type Limits struct {
	Memory string
	Pids   int
	CPUs   string
}

const (
	DefaultMemory = "4g"
	DefaultPids   = 1024
	DefaultCPUs   = "2"
)

// Limits returns the runner's ceilings with defaults filled in.
func (r Runner) Limits() Limits {
	l := Limits{Memory: r.Memory, Pids: r.Pids, CPUs: r.CPUs}
	if l.Memory == "" {
		l.Memory = DefaultMemory
	}
	if l.Pids <= 0 {
		l.Pids = DefaultPids
	}
	if l.CPUs == "" {
		l.CPUs = DefaultCPUs
	}
	return l
}

var (
	memorySize = regexp.MustCompile(`^[1-9][0-9]*[bkmgBKMG]?$`) // 0 would mean unlimited
	cpuCount   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

// ID is recorded in attestations so the guard can reject checks that ran in
// a different environment than the constitution demands. Resource limits are
// deliberately not part of it: tuning them must not invalidate attestations
// already made under the same image and engine.
func (r Runner) ID() string {
	if r.Kind == "container" {
		return "container:" + r.Engine + ":" + r.Image
	}
	return "local"
}

type Guards struct {
	Paths []PathGuard `toml:"paths"`
	Blobs BlobGuard   `toml:"blobs"`
}

// DefaultBlobMaxBytes is the largest blob a commit may add or change when the
// constitution sets no limit.
const DefaultBlobMaxBytes int64 = 1 << 20

// BlobGuard keeps built artifacts out of history: the merge guard rejects a
// commit that adds or changes a blob over the size limit, or an executable
// binary (ELF, Mach-O, PE), unless its path is allowed.
type BlobGuard struct {
	// MaxBytes is the size limit; 0 means DefaultBlobMaxBytes.
	MaxBytes int64 `toml:"max_bytes,omitempty"`
	// Allow lists paths exempt from both limits, in MatchPath syntax.
	Allow []string `toml:"allow,omitempty"`
}

// MaxBytesOrDefault is the blob size limit with the default applied.
func (b BlobGuard) MaxBytesOrDefault() int64 {
	if b.MaxBytes > 0 {
		return b.MaxBytes
	}
	return DefaultBlobMaxBytes
}

// Allows reports whether p is exempt from the blob rules.
func (b BlobGuard) Allows(p string) bool {
	return slices.ContainsFunc(b.Allow, func(pattern string) bool { return MatchPath(pattern, p) })
}

type PathGuard struct {
	Pattern string   `toml:"pattern"`
	Roles   []string `toml:"roles"`
}

func Load(file string) (Constitution, string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Constitution{}, "", err
	}
	c, err := Parse(data)
	if err != nil {
		return Constitution{}, "", fmt.Errorf("%s: %w", file, err)
	}
	sum := sha256.Sum256(data)
	return c, "sha256:" + hex.EncodeToString(sum[:]), nil
}

func Parse(data []byte) (Constitution, error) {
	var c Constitution
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return Constitution{}, fmt.Errorf("parse constitution: %w", err)
	}
	if c.Runner.Kind == "container" && c.Runner.Engine == "" {
		c.Runner.Engine = "docker"
	}
	if err := c.validate(); err != nil {
		return Constitution{}, err
	}
	if c.Runner.Kind == "container" {
		l := c.Runner.Limits()
		c.Runner.Memory, c.Runner.Pids, c.Runner.CPUs = l.Memory, l.Pids, l.CPUs
	}
	return c, nil
}

func (c Constitution) validate() error {
	switch c.Runner.Kind {
	case "local":
	case "container":
		if c.Runner.Image == "" {
			return errors.New("runner kind container requires runner.image")
		}
	default:
		return fmt.Errorf("runner.kind %q: want local or container", c.Runner.Kind)
	}
	if c.Runner.Memory != "" && !memorySize.MatchString(c.Runner.Memory) {
		return fmt.Errorf("runner.memory %q: want a size like 4g or 512m", c.Runner.Memory)
	}
	if c.Runner.Pids < 0 {
		return fmt.Errorf("runner.pids %d: must be positive", c.Runner.Pids)
	}
	if c.Runner.CPUs != "" {
		if n, err := strconv.ParseFloat(c.Runner.CPUs, 64); err != nil || n <= 0 || !cpuCount.MatchString(c.Runner.CPUs) {
			return fmt.Errorf("runner.cpus %q: want a positive number like 2 or 0.5", c.Runner.CPUs)
		}
	}
	if c.Checks.ColdTimeout != "" {
		if d, err := time.ParseDuration(c.Checks.ColdTimeout); err != nil || d <= 0 {
			return fmt.Errorf("checks.cold_timeout %q: want a positive duration like 2h", c.Checks.ColdTimeout)
		}
	}
	if c.Checks.WarnAfter != "" {
		if d, err := time.ParseDuration(c.Checks.WarnAfter); err != nil || d <= 0 {
			return fmt.Errorf("checks.warn_after %q: want a positive duration like 20m", c.Checks.WarnAfter)
		}
	}
	if c.Checks.Timeout != "" {
		if d, err := time.ParseDuration(c.Checks.Timeout); err != nil || d <= 0 {
			return fmt.Errorf("checks.timeout %q: want a positive duration like 30m", c.Checks.Timeout)
		}
	}
	if err := c.CITime.validate(); err != nil {
		return err
	}
	if err := c.Deploys.validate(); err != nil {
		return err
	}
	switch c.Trust.Level {
	case "none":
	case "attest":
		if c.Runner.Kind != "container" {
			return errors.New("trust level attest requires runner kind container")
		}
	default:
		return fmt.Errorf("trust.level %q: want none or attest", c.Trust.Level)
	}
	if len(c.Checks.Required) == 0 {
		return errors.New("checks.required is empty; the merge guard would accept anything")
	}
	seen := map[string]bool{}
	for _, check := range c.Checks.Required {
		if check.Name == "" || check.Command == "" {
			return errors.New("every required check needs a name and a command")
		}
		if seen[check.Name] {
			return fmt.Errorf("duplicate required check %q", check.Name)
		}
		seen[check.Name] = true
		if check.SkipForDocsOnly && len(c.Checks.DocsPaths) == 0 {
			return fmt.Errorf("check %q skips docs-only commits but checks.docs_paths is empty", check.Name)
		}
	}
	for _, pattern := range c.Checks.DocsPaths {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("checks.docs_paths pattern %q: %w", pattern, err)
		}
	}
	if _, err := c.TrustedKeys(); err != nil {
		return err
	}
	for _, k := range c.Trust.Keys {
		for _, role := range k.Roles {
			if !slices.Contains(Roles, role) {
				return fmt.Errorf("trust key %q: unknown role %q", k.Name, role)
			}
		}
	}
	for _, g := range c.Guards.Paths {
		if g.Pattern == "" || len(g.Roles) == 0 {
			return errors.New("every path guard needs a pattern and at least one role")
		}
		// Validate pattern syntax for non-/** patterns
		if !strings.HasSuffix(g.Pattern, "/**") {
			_, err := path.Match(g.Pattern, "")
			if err != nil {
				return fmt.Errorf("path guard pattern %q: %w", g.Pattern, err)
			}
		}
		for _, role := range g.Roles {
			if !slices.Contains(Roles, role) {
				return fmt.Errorf("path guard %q: unknown role %q", g.Pattern, role)
			}
		}
	}
	if c.Guards.Blobs.MaxBytes < 0 {
		return errors.New("guards.blobs.max_bytes must not be negative")
	}
	for _, pattern := range c.Guards.Blobs.Allow {
		if !strings.HasSuffix(pattern, "/**") {
			if _, err := path.Match(pattern, ""); err != nil {
				return fmt.Errorf("guards.blobs.allow pattern %q: %w", pattern, err)
			}
		}
	}
	if err := c.validateRemotes(); err != nil {
		return err
	}
	return c.validateGovernance()
}

func (c Constitution) TrustedKeys() (map[string]ed25519.PublicKey, error) {
	keys := make(map[string]ed25519.PublicKey, len(c.Trust.Keys))
	for _, k := range c.Trust.Keys {
		pub, err := attest.ParsePublicKey(k.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("trust key %q: %w", k.Name, err)
		}
		keys[attest.KeyID(pub)] = pub
	}
	return keys, nil
}

// KeyRoles maps key ID to the roles that key may attest as. A key with an
// empty list may attest as any role.
func (c Constitution) KeyRoles() (map[string][]string, error) {
	roles := make(map[string][]string, len(c.Trust.Keys))
	for _, k := range c.Trust.Keys {
		pub, err := attest.ParsePublicKey(k.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("trust key %q: %w", k.Name, err)
		}
		roles[attest.KeyID(pub)] = k.Roles
	}
	return roles, nil
}

// AllowedRoles returns the roles permitted to change p, and whether any path
// guard covers it. The first matching guard wins.
func (c Constitution) AllowedRoles(p string) ([]string, bool) {
	for _, g := range c.Guards.Paths {
		if MatchPath(g.Pattern, p) {
			return g.Roles, true
		}
	}
	return nil, false
}

// MatchPath matches slash-separated repository paths with path.Match; a
// trailing "/**" matches a directory and everything beneath it.
func MatchPath(pattern, p string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "/**"); ok {
		return p == prefix || strings.HasPrefix(p, prefix+"/")
	}
	ok, err := path.Match(pattern, p)
	return err == nil && ok
}
