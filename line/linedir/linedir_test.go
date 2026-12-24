package linedir

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Fewbytes/sweatshop/line/constitution"
	"github.com/Fewbytes/sweatshop/line/gitx"
	"github.com/Fewbytes/sweatshop/line/gitx/gittest"
)

// ok checks a git call: ok(t)(gittest.Git(...)).
func ok(t *testing.T) func(string, error) {
	return func(_ string, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func sourceRepo(t *testing.T) gitx.Repo {
	t.Helper()
	ctx := context.Background()
	src := gitx.Repo{Dir: t.TempDir()}
	ok(t)(gittest.Git(ctx, src.Dir, "init", "--quiet", "--initial-branch=master"))
	ok(t)(gittest.Git(ctx, src.Dir, "config", "user.name", "test"))
	ok(t)(gittest.Git(ctx, src.Dir, "config", "user.email", "test@example.com"))
	if err := os.WriteFile(filepath.Join(src.Dir, "README"), []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	ok(t)(gittest.Git(ctx, src.Dir, "add", "README"))
	ok(t)(gittest.Git(ctx, src.Dir, "commit", "--quiet", "-m", "seed"))
	return src
}

func initLine(t *testing.T) (Line, gitx.Repo) {
	t.Helper()
	src := sourceRepo(t)
	l, err := Init(context.Background(), InitOptions{Dir: filepath.Join(t.TempDir(), "line"), Source: src.Dir})
	if err != nil {
		t.Fatal(err)
	}
	return l, src
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestInitCreatesLayout(t *testing.T) {
	ctx := context.Background()
	l, src := initLine(t)
	if l.Port != 7468 || l.Engine != "docker" || l.Image != "sweatshop-station:dev" || len(l.Stations) != 2 {
		t.Fatalf("defaults: %+v", l)
	}
	for _, s := range l.Stations {
		if s.AgentID != s.Name {
			t.Errorf("agent id %q != name %q", s.AgentID, s.Name)
		}
		for _, f := range []string{s.KeyFile, s.TokenFile} {
			if m := mode(t, f); m != 0o600 {
				t.Errorf("%s mode = %o", f, m)
			}
		}
		if _, err := os.Stat(s.KeyFile + ".pub"); err != nil {
			t.Error(err)
		}
		if m := mode(t, s.StateDir); m != 0o700 {
			t.Errorf("state dir mode = %o", m)
		}
		tok, err := s.Token()
		if err != nil || len(tok) != 64 {
			t.Errorf("token = %q, %v", tok, err)
		}
	}
	c, _, err := constitution.Load(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	if c.Trust.Level != "attest" || len(c.Trust.Keys) != 2 {
		t.Fatalf("trust = %+v", c.Trust)
	}
	if c.Trust.Keys[0].Roles[0] != "maker" || c.Trust.Keys[1].Roles[0] != "andon" {
		t.Fatalf("roles = %+v", c.Trust.Keys)
	}
	// The check definition lives in the candidate; makers must not be able to
	// weaken it (ruling R13). Only gemba may change it, and M1 has no gemba
	// station, so in practice only the owner, directly on the host.
	for _, p := range []string{"justfile", "station/Dockerfile", "station/entrypoint.sh", "acceptance/smoke_test.go"} {
		roles, covered := c.AllowedRoles(p)
		if !covered || len(roles) != 1 || roles[0] != "gemba" {
			t.Errorf("AllowedRoles(%q) = %v %v, want [gemba]", p, roles, covered)
		}
	}
	if _, covered := c.AllowedRoles("line/maker/runner.go"); covered {
		t.Error("ordinary source is role-gated")
	}
	want, err := gittest.Git(ctx, src.Dir, "rev-parse", "refs/heads/master")
	if err != nil {
		t.Fatal(err)
	}
	got, err := gittest.Git(ctx, l.Remote, "rev-parse", "refs/heads/master")
	if err != nil || got != want {
		t.Fatalf("remote master = %q, %v; want %q", got, err, want)
	}
	if _, err := os.Stat(filepath.Join(l.Remote, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRoundTrips(t *testing.T) {
	l, _ := initLine(t)
	got, err := Load(l.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Port != l.Port || got.Remote != l.Remote || got.Engine != l.Engine || got.Image != l.Image ||
		len(got.Stations) != 2 || got.Stations[0] != l.Stations[0] || got.Stations[1] != l.Stations[1] {
		t.Fatalf("got %+v, want %+v", got, l)
	}
}

func TestLoadReadsStorageTable(t *testing.T) {
	l, _ := initLine(t)
	path := filepath.Join(l.Dir, "line.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(table string) {
		t.Helper()
		if err := os.WriteFile(path, append(data, []byte(table)...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("\n[storage]\nbucket = \"reports\"\nendpoint = \"http://minio:9000\"\nregion = \"eu-1\"\nprefix = \"p/\"\n")
	got, err := Load(l.Dir)
	want := Storage{Bucket: "reports", Endpoint: "http://minio:9000", Region: "eu-1", Prefix: "p/"}
	if err != nil || got.Storage != want {
		t.Fatalf("Storage = %+v, %v; want %+v", got.Storage, err, want)
	}
	write("\n[storage]\nbucket = \"reports\"\n")
	if _, err := Load(l.Dir); err == nil {
		t.Fatal("Load accepted [storage] without an endpoint")
	}
}

func TestInitRefusesNonEmptyDir(t *testing.T) {
	src := sourceRepo(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(context.Background(), InitOptions{Dir: dir, Source: src.Dir}); err == nil {
		t.Fatal("init into non-empty dir succeeded")
	}
}

func TestLoadRejectsLooseModes(t *testing.T) {
	for _, pick := range []func(Station) string{
		func(s Station) string { return s.TokenFile },
		func(s Station) string { return s.KeyFile },
	} {
		l, _ := initLine(t)
		if err := os.Chmod(pick(l.Stations[0]), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(l.Dir); err == nil {
			t.Fatal("Load accepted a world-readable secret")
		}
	}
}

func TestLoadRejectsMissingKey(t *testing.T) {
	l, _ := initLine(t)
	if err := os.Remove(l.Stations[1].KeyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(l.Dir); err == nil {
		t.Fatal("Load accepted a missing key")
	}
}

func TestAddStation(t *testing.T) {
	l, _ := initLine(t)
	st, err := AddStation(l.Dir, StationSpec{Name: "viceroy-1", Role: "viceroy"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{st.KeyFile, st.TokenFile} {
		if m := mode(t, f); m != 0o600 {
			t.Errorf("%s mode = %o", f, m)
		}
	}
	if _, err := os.Stat(filepath.Join(l.Dir, "stations", "viceroy-1", "station.toml")); err != nil {
		t.Error(err)
	}
	got, err := Load(l.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Stations) != 3 || got.Stations[2].Name != "viceroy-1" || got.Stations[2].Role != "viceroy" || got.Stations[2].AgentID != "viceroy-1" {
		t.Fatalf("stations = %+v", got.Stations)
	}
	c, _, err := constitution.Load(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	roles, err := c.KeyRoles()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Trust.Keys) != 3 {
		t.Fatalf("keys = %+v", c.Trust.Keys)
	}
	k := c.Trust.Keys[2]
	if k.Name != "viceroy-1" || len(k.Roles) != 1 || k.Roles[0] != "viceroy" || len(roles) != 3 {
		t.Fatalf("key = %+v roles = %v", k, roles)
	}
	pub, err := os.ReadFile(st.KeyFile + ".pub")
	if err != nil || strings.TrimSpace(string(pub)) != k.PublicKey {
		t.Fatalf("trusted key %q does not match %q (%v)", k.PublicKey, pub, err)
	}
}

func TestAddStationCommitsKeyOntoConstitutionRef(t *testing.T) {
	ctx := context.Background()
	l, _ := initLine(t)
	repo := gitx.Repo{Dir: l.Remote}
	file, err := os.ReadFile(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	// The ref carries a setting the file lacks, as after an approved proposal.
	refData := append(file, []byte("\n[channel]\nkind = \"discord\"\nchannel = \"123456789\"\ntransport = \"gateway\"\n")...)
	if _, err := CommitConstitution(ctx, repo, refData, "", "seed", "line"); err != nil {
		t.Fatal(err)
	}
	if _, err := AddStation(l.Dir, StationSpec{Name: "viceroy-1", Role: "viceroy"}); err != nil {
		t.Fatal(err)
	}
	onRef, err := repo.ReadBlob(ctx, ConstitutionRef+":"+ConstitutionBlob)
	if err != nil {
		t.Fatal(err)
	}
	c, err := constitution.Parse(onRef)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Trust.Keys) != 3 || c.Trust.Keys[2].Name != "viceroy-1" || !strings.Contains(string(onRef), `transport = "gateway"`) {
		t.Fatalf("ref constitution = %s", onRef)
	}
	exported, err := os.ReadFile(l.Constitution)
	if err != nil || string(exported) != string(onRef) {
		t.Fatalf("constitution.toml is not an export of the ref: %v\n%s", err, exported)
	}
	log, err := gittest.Git(ctx, repo.Dir, "log", "--format=%s", ConstitutionRef)
	if err != nil || !strings.Contains(log, "station add viceroy-1") {
		t.Fatalf("log = %q, %v", log, err)
	}
}

func TestAddStationRefusals(t *testing.T) {
	l, _ := initLine(t)
	before, err := os.ReadFile(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []StationSpec{
		{"maker-1", "maker"}, // existing name
		{"x-1", "overlord"},  // unknown role
		{"../evil", "maker"}, // bad name
		{"", "maker"},
	} {
		if _, err := AddStation(l.Dir, spec); err == nil {
			t.Errorf("AddStation(%+v) succeeded", spec)
		}
	}
	after, _ := os.ReadFile(l.Constitution)
	if string(before) != string(after) {
		t.Error("constitution changed by refused adds")
	}
	if got, err := Load(l.Dir); err != nil || len(got.Stations) != 2 {
		t.Fatalf("stations = %+v, %v", got.Stations, err)
	}
	if _, err := os.Stat(filepath.Join(l.Dir, "stations", "x-1")); err == nil {
		t.Error("refused station left files behind")
	}
}

func TestInitWritesGovernance(t *testing.T) {
	src := sourceRepo(t)
	l, err := Init(context.Background(), InitOptions{
		Dir: filepath.Join(t.TempDir(), "line"), Source: src.Dir,
		SovereignName: "alice", SovereignDiscord: "123", Channel: "456",
	})
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := constitution.Load(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	if c.Sovereign != (constitution.Sovereign{Name: "alice", Discord: "123"}) ||
		c.Channel != (constitution.Channel{Kind: "discord", Channel: "456"}) {
		t.Fatalf("governance = %+v %+v", c.Sovereign, c.Channel)
	}
	if _, err := Init(context.Background(), InitOptions{
		Dir: filepath.Join(t.TempDir(), "line"), Source: src.Dir, SovereignName: "alice",
	}); err == nil {
		t.Fatal("sovereign name without discord ID accepted")
	}
}

// TestOnboardingExampleExtendsDefaultStationImage keeps the worked example in
// docs/onboarding on the image `line init` defaults to, and on the base's user
// and entrypoint contract.
func TestOnboardingExampleExtendsDefaultStationImage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "onboarding", "example-project", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	l, _ := initLine(t)
	if want := "ARG BASE_IMAGE=" + l.Image; lines[0] != want {
		t.Errorf("example starts with %q, want %q", lines[0], want)
	}
	if want := "FROM ${BASE_IMAGE}"; lines[1] != want {
		t.Errorf("example second instruction is %q, want %q", lines[1], want)
	}
	if last := lines[len(lines)-1]; last != "USER agent" {
		t.Errorf("example ends with %q, want USER agent", last)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "ENTRYPOINT") || strings.HasPrefix(l, "CMD") {
			t.Errorf("example overrides the base entrypoint contract: %q", l)
		}
	}
}

func TestLoadReadsLineNetworkAndRejectsOptionLikeName(t *testing.T) {
	l, _ := initLine(t)
	path := filepath.Join(l.Dir, "line.toml")
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("network = \"sweatshop-a\"\n"), orig...), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(l.Dir)
	if err != nil || got.Network != "sweatshop-a" {
		t.Fatalf("Load network = %q, %v; want sweatshop-a", got.Network, err)
	}
	if err := os.WriteFile(path, append([]byte("network = \"--privileged\"\n"), orig...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(l.Dir); err == nil {
		t.Fatal("Load accepted an option-like network name")
	}
}

func TestLoadReadsLineURLAndStationURLFallsBackToHostGateway(t *testing.T) {
	l, _ := initLine(t)
	if want := fmt.Sprintf("http://host.containers.internal:%d", l.Port); l.StationURL() != want {
		t.Fatalf("StationURL without url = %q, want %q", l.StationURL(), want)
	}
	path := filepath.Join(l.Dir, "line.toml")
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("url = \"http://sweatshop-a-serve:7469\"\n"), orig...), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(l.Dir)
	if err != nil || got.URL != "http://sweatshop-a-serve:7469" || got.StationURL() != got.URL {
		t.Fatalf("Load url = %q, StationURL = %q, %v", got.URL, got.StationURL(), err)
	}
	if err := os.WriteFile(path, append([]byte("url = \"serve:7469\"\n"), orig...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(l.Dir); err == nil {
		t.Fatal("Load accepted a url without http scheme")
	}
}

func TestRemoveStationRevokesOnlyThatToken(t *testing.T) {
	ctx := context.Background()
	l, _ := initLine(t)
	repo := gitx.Repo{Dir: l.Remote}
	file, err := os.ReadFile(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CommitConstitution(ctx, repo, file, "", "seed", "line"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"king-mcp", "king-laptop"} {
		if _, err := AddStation(l.Dir, StationSpec{Name: name, Role: "owner"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveStation(l.Dir, "king-mcp", false); err != nil {
		t.Fatal(err)
	}
	got, err := Load(l.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range got.Stations {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "maker-1,andon-1,king-laptop" {
		t.Fatalf("stations = %v", names)
	}
	if _, err := os.Stat(filepath.Join(l.Dir, "stations", "king-mcp")); !os.IsNotExist(err) {
		t.Errorf("station directory survived: %v", err)
	}
	onRef, err := repo.ReadBlob(ctx, ConstitutionRef+":"+ConstitutionBlob)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := os.ReadFile(l.Constitution)
	if err != nil || string(exported) != string(onRef) {
		t.Fatalf("constitution.toml is not an export of the ref: %v", err)
	}
	c, err := constitution.Parse(onRef)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, k := range c.Trust.Keys {
		keys = append(keys, k.Name)
	}
	if strings.Join(keys, ",") != "maker-1,andon-1,king-laptop" {
		t.Fatalf("trusted keys = %v", keys)
	}
	log, err := gittest.Git(ctx, repo.Dir, "log", "--format=%s", ConstitutionRef)
	if err != nil || !strings.Contains(log, "station remove king-mcp") {
		t.Fatalf("log = %q, %v", log, err)
	}
}

func TestRemoveStationKeepsTheLastOfARole(t *testing.T) {
	l, _ := initLine(t)
	before, err := os.ReadFile(l.Constitution)
	if err != nil {
		t.Fatal(err)
	}
	if err := RemoveStation(l.Dir, "maker-1", true); err == nil || !strings.Contains(err.Error(), "last maker station") {
		t.Fatalf("removing the last maker: err = %v", err)
	}
	if err := RemoveStation(l.Dir, "nobody", false); err == nil {
		t.Fatal("removing an unknown station succeeded")
	}
	after, _ := os.ReadFile(l.Constitution)
	if string(before) != string(after) {
		t.Error("constitution changed by refused removals")
	}
	if got, err := Load(l.Dir); err != nil || len(got.Stations) != 2 {
		t.Fatalf("stations = %+v, %v", got.Stations, err)
	}
}

func TestRemoveStationLastOwnerNeedsForce(t *testing.T) {
	l, _ := initLine(t)
	if _, err := AddStation(l.Dir, StationSpec{Name: "king", Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	err := RemoveStation(l.Dir, "king", false)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("err = %v, want a refusal naming --force", err)
	}
	if err := RemoveStation(l.Dir, "king", true); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(l.Dir); err != nil || len(got.Stations) != 2 {
		t.Fatalf("stations = %+v, %v", got.Stations, err)
	}
}
